package main

import (
	"strconv"
	"testing"
)

// reserveOrder for weighted sets: the spill past a full winner
// (gpustack/gpustack#7224). The store's Reserve is stood in for by reading the
// published snapshot the way the walk would: the first candidate in the order
// that is not at its cap is the one that would be reserved.

func weight(v int64) *int64 { return &v }

func candidateNames(order []Candidate) []string {
	out := make([]string, 0, len(order))
	for _, c := range order {
		out = append(out, c.Cluster)
	}
	return out
}

func firstAvailable(order []Candidate) string {
	for _, c := range order {
		if !snapshotAtCap(c) {
			return c.Cluster
		}
	}
	return ""
}

// The issue's own example: A 60 / B 30 / C 10 with A full. Over many request
// ids the first available slot splits 75/25 between B and C.
func TestWeightedSpillRedistributesProportionally(t *testing.T) {
	set := CandidateSet{Candidates: []Candidate{
		{Cluster: "a", Weight: weight(60), Inflight: 1, MaxRunningRequests: 1},
		{Cluster: "b", Weight: weight(30)},
		{Cluster: "c", Weight: weight(10)},
	}}
	counts := map[string]int{}
	const n = 20000
	for i := 0; i < n; i++ {
		reqID := strconv.Itoa(i)
		got := firstAvailable(reserveOrder(set, selectWeighted(set, reqID), nil, reqID))
		if got != "b" && got != "c" {
			t.Fatalf("spilled to %q, want b or c", got)
		}
		counts[got]++
	}
	if share := float64(counts["b"]) / float64(n); share < 0.73 || share > 0.77 {
		t.Errorf("b share with a full = %.3f, want ~0.750 (counts %v)", share, counts)
	}
}

// Nothing full: the walk leads with the ordinary weighted winner, so the split
// is "restored automatically" -- and every candidate is in the walk.
func TestWeightedSpillKeepsSplitWhenAllAvailable(t *testing.T) {
	set := CandidateSet{Candidates: []Candidate{
		{Cluster: "a", Weight: weight(60)},
		{Cluster: "b", Weight: weight(30)},
		{Cluster: "c", Weight: weight(10)},
	}}
	first := map[string]int{}
	const n = 20000
	for i := 0; i < n; i++ {
		reqID := strconv.Itoa(i)
		pick := selectWeighted(set, reqID)
		got := reserveOrder(set, pick, nil, reqID)
		if got[0].Cluster != pick.Cluster || len(got) != 3 {
			t.Fatalf("order = %v for winner %s, want the winner first and all 3", got, pick.Cluster)
		}
		first[got[0].Cluster]++
	}
	for cluster, want := range map[string]float64{"a": .6, "b": .3, "c": .1} {
		if share := float64(first[cluster]) / float64(n); share < want-0.02 || share > want+0.02 {
			t.Errorf("%s first-share = %.3f, want ~%.2f", cluster, share, want)
		}
	}
}

// The snapshot orders the walk, it never excludes: a target the snapshot shows
// as full is still walked, last. A snapshot-full **winner** still leads -- the
// dice chose it and the reserve may well find room.
func TestWeightedSpillSnapshotFullIsLastButPresent(t *testing.T) {
	set := CandidateSet{Candidates: []Candidate{
		{Cluster: "a", Weight: weight(1), Inflight: 5, MaxRunningRequests: 4},
		{Cluster: "b", Weight: weight(1), Inflight: 2, MaxRunningRequests: 2},
		{Cluster: "c", Weight: weight(1)},
	}}
	got := reserveOrder(set, &set.Candidates[2], nil, "req")
	if len(got) != 3 || got[0].Cluster != "c" {
		t.Fatalf("spill order = %v, want c first and all 3", got)
	}
	for _, c := range got[1:] {
		if c.Cluster == "c" {
			t.Errorf("an available target was walked behind a snapshot-full one: %v", got)
		}
	}
	got = reserveOrder(set, &set.Candidates[0], nil, "req")
	if got[0].Cluster != "a" || len(got) != 3 {
		t.Errorf("a snapshot-full winner was displaced: %v", got)
	}
}

// Main peers before the fallback tier; the fallback tier is still reached
// once the main tier is full.
func TestWeightedSpillPrefersWinnerTier(t *testing.T) {
	set := CandidateSet{Candidates: []Candidate{
		{Cluster: "a", Weight: weight(1), Inflight: 1, MaxRunningRequests: 1},
		{Cluster: "f", Weight: weight(1), Fallback: true},
		{Cluster: "b", Weight: weight(1)},
	}}
	got := reserveOrder(set, &set.Candidates[0], nil, "req")
	if len(got) != 3 || got[1].Cluster != "b" || got[2].Cluster != "f" {
		t.Errorf("spill order = %v, want [a b f]", got)
	}
}

// A zero-weight canary is never drawn while anything weighted is left, but it
// stays in the walk (zero share, not unreachable), in published order. An
// all-zero set is uniform at every draw.
func TestWeightedSpillZeroWeightIsTail(t *testing.T) {
	zero := weight(0)
	set := CandidateSet{Candidates: []Candidate{
		{Cluster: "a", Weight: weight(1)},
		{Cluster: "canary", Weight: zero},
		{Cluster: "canary2", Weight: zero},
		{Cluster: "b", Weight: weight(1)},
	}}
	for i := 0; i < 200; i++ {
		reqID := strconv.Itoa(i)
		pick := selectWeighted(set, reqID)
		got := reserveOrder(set, pick, nil, reqID)
		second := "a"
		if pick.Cluster == "a" {
			second = "b"
		}
		want := []string{pick.Cluster, second, "canary", "canary2"}
		if names := candidateNames(got); !equal(names, want) {
			t.Fatalf("order = %v, want %v", names, want)
		}
	}
	allZero := CandidateSet{Candidates: []Candidate{
		{Cluster: "a", Weight: zero}, {Cluster: "b", Weight: zero}, {Cluster: "c", Weight: zero},
	}}
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		reqID := strconv.Itoa(i)
		got := reserveOrder(allZero, uniformPick(allZero, reqID), nil, reqID)
		if len(got) != 3 {
			t.Fatalf("all-zero order = %v, want all 3", got)
		}
		seen[got[1].Cluster] = true
	}
	if len(seen) != 3 {
		t.Errorf("all-zero draws should be uniform, so every candidate should reach slot 2 across firsts; saw %v", seen)
	}
}

// A zero-weight candidate is behind EVERY positive-weight one, including a
// snapshot-full positive-weight target whose snapshot is stale: B has in fact
// freed a slot, so B must be tried before the canary sees any traffic.
func TestWeightedSpillZeroWeightBehindStaleFull(t *testing.T) {
	set := CandidateSet{Candidates: []Candidate{
		{Cluster: "a", Weight: weight(1), Inflight: 1, MaxRunningRequests: 1},
		{Cluster: "z", Weight: weight(0)},
		{Cluster: "b", Weight: weight(1), Inflight: 9, MaxRunningRequests: 1},
	}}
	got := reserveOrder(set, &set.Candidates[0], nil, "req")
	if want := []string{"a", "b", "z"}; !equal(candidateNames(got), want) {
		t.Errorf("order = %v, want %v", candidateNames(got), want)
	}
}

// Regression for the hash the draws use: with FNV-1a over `reqID + "#" + step`
// the per-step values were correlated, and four equal-weight targets with A
// and C actually full sent ~58% to B rather than 50%. Stale snapshots (every
// target looks under cap) so the reserve, not the order, finds them full.
func TestWeightedSpillDrawsAreUncorrelatedAcrossSteps(t *testing.T) {
	set := CandidateSet{Candidates: []Candidate{
		{Cluster: "a", Weight: weight(1), MaxRunningRequests: 1},
		{Cluster: "b", Weight: weight(1), MaxRunningRequests: 1},
		{Cluster: "c", Weight: weight(1), MaxRunningRequests: 1},
		{Cluster: "d", Weight: weight(1), MaxRunningRequests: 1},
	}}
	full := map[string]bool{"a": true, "c": true}
	counts := map[string]int{}
	const n = 100000
	for i := 0; i < n; i++ {
		reqID := "req-" + strconv.Itoa(i)
		order := reserveOrder(set, selectWeighted(set, reqID), nil, reqID)
		for _, c := range order {
			if !full[c.Cluster] {
				counts[c.Cluster]++
				break
			}
		}
	}
	share := float64(counts["b"]) / float64(n)
	if share < 0.485 || share > 0.515 {
		t.Errorf("b share with a and c full = %.3f, want ~0.500 (counts %v)", share, counts)
	}
}

// A weighted winner with only zero-weight peers: the peers are not an
// "all-zero set" (the winner carries the weight), so they keep their
// published order rather than being shuffled by the uniform branch.
func TestWeightedSpillWeightedWinnerKeepsZeroTailInOrder(t *testing.T) {
	set := CandidateSet{Candidates: []Candidate{
		{Cluster: "a", Weight: weight(1)},
		{Cluster: "z", Weight: weight(0)},
		{Cluster: "z2", Weight: weight(0)},
	}}
	for i := 0; i < 500; i++ {
		reqID := "req-" + strconv.Itoa(i)
		if got := candidateNames(reserveOrder(set, &set.Candidates[0], nil, reqID)); !equal(got, []string{"a", "z", "z2"}) {
			t.Fatalf("req %s: order = %v, want [a z z2] in published order", reqID, got)
		}
	}
}

// Deterministic for a retried request, deduplicated by Key, and it does not
// mutate the published candidate set.
func TestWeightedSpillDeterministicAndNonMutating(t *testing.T) {
	set := CandidateSet{Candidates: []Candidate{
		{Cluster: "a", Weight: weight(3), TargetID: "1"},
		{Cluster: "b", Weight: weight(1)},
		{Cluster: "a", Weight: weight(3), TargetID: "1"}, // duplicate Key: dropped
		{Cluster: "c", Weight: weight(2)},
	}}
	pick := &set.Candidates[1]
	first := reserveOrder(set, pick, nil, "req-1")
	for i := 0; i < 50; i++ {
		if got := reserveOrder(set, pick, nil, "req-1"); !equal(candidateNames(got), candidateNames(first)) {
			t.Fatalf("order changed between identical calls: %v vs %v", got, first)
		}
	}
	if len(first) != 3 {
		t.Errorf("order = %v, want 3 unique targets", first)
	}
	if set.Candidates[0].Cluster != "a" || set.Candidates[1].Cluster != "b" || set.Candidates[3].Cluster != "c" {
		t.Error("spill order mutated the published candidates")
	}
}
