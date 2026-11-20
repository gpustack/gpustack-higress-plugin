package main

import "testing"

func TestMatchIsCandidateScoped(t *testing.T) {
	s := newPrefixStore(100)
	hashes := []uint64{1, 2, 3}
	s.add("candidate-a", hashes)

	if got := s.matchLen("candidate-a", hashes); got != 3 {
		t.Fatalf("candidate-a match = %d, want 3", got)
	}
	if got := s.matchLen("candidate-b", hashes); got != 0 {
		t.Fatalf("candidate-b match = %d, want 0", got)
	}
}

// A longer prompt whose first blocks are the same must match only the blocks
// that are actually present: matching walks from the end and stops at the
// first hash the instance holds.
func TestMatchCountsLeadingBlocks(t *testing.T) {
	s := newPrefixStore(100)
	s.add("c", []uint64{1, 2})

	if got := s.matchLen("c", []uint64{1, 2, 3}); got != 2 {
		t.Fatalf("match = %d, want the two held blocks", got)
	}
	if got := s.matchLen("c", []uint64{3, 4}); got != 0 {
		t.Fatalf("match = %d, want 0 (no shared blocks)", got)
	}
}

func TestLRUEvictsOldestAndIndexStaysExact(t *testing.T) {
	s := newPrefixStore(2)
	s.add("c", []uint64{1})
	s.add("c", []uint64{2})
	s.add("c", []uint64{3})

	if got := s.matchLen("c", []uint64{1}); got != 0 {
		t.Fatalf("oldest hash survived eviction: match = %d", got)
	}
	if got := s.matchLen("c", []uint64{2}); got != 1 {
		t.Fatalf("hash 2 match = %d, want 1", got)
	}
	if got := s.matchLen("c", []uint64{3}); got != 1 {
		t.Fatalf("hash 3 match = %d, want 1", got)
	}
	if n := s.order.Len(); n != 2 {
		t.Fatalf("store holds %d entries, want the capacity of 2", n)
	}
}

func TestAddTouchesExistingEntry(t *testing.T) {
	s := newPrefixStore(2)
	s.add("c", []uint64{1})
	s.add("c", []uint64{2})
	// Touching 1 must make 2 the eviction victim.
	s.add("c", []uint64{1})
	s.add("c", []uint64{3})

	if got := s.matchLen("c", []uint64{2}); got != 0 {
		t.Fatalf("least recently used entry survived: match = %d", got)
	}
	if got := s.matchLen("c", []uint64{1}); got != 1 {
		t.Fatalf("touched entry was evicted: match = %d", got)
	}
}

func TestPrefixScoresRatioAndSubset(t *testing.T) {
	s := newPrefixStore(100)
	hashes := []uint64{1, 2, 3, 4}
	s.add("a", hashes[:2])
	s.add("b", hashes)

	scores := prefixScores(s, hashes, []candidate{
		{Cluster: "a"},
		{Cluster: "b"},
		{Cluster: "c"},
	})

	if scores["a"] != 0.5 {
		t.Errorf("a = %v, want 0.5", scores["a"])
	}
	if scores["b"] != 1.0 {
		t.Errorf("b = %v, want 1.0", scores["b"])
	}
	if _, ok := scores["c"]; ok {
		t.Errorf("a miss must be absent from the map, got %v", scores["c"])
	}
}

// Candidates sharing a cluster but differing in targetId are separate
// identities; the score map must follow Candidate.Key().
func TestPrefixScoresUseCandidateKey(t *testing.T) {
	s := newPrefixStore(100)
	hashes := []uint64{42}
	s.add("cluster\x00target-1", hashes)

	scores := prefixScores(s, hashes, []candidate{
		{Cluster: "cluster", TargetID: "target-1"},
		{Cluster: "cluster", TargetID: "target-2"},
	})

	if scores["cluster\x00target-1"] != 1.0 {
		t.Fatalf("target-1 = %v, want 1.0", scores["cluster\x00target-1"])
	}
	if _, ok := scores["cluster\x00target-2"]; ok {
		t.Fatal("a different target must not inherit the hit")
	}
}

func TestPrefixScoresEmptyChainAbstains(t *testing.T) {
	s := newPrefixStore(100)
	if scores := prefixScores(s, nil, []candidate{{Cluster: "a"}}); len(scores) != 0 {
		t.Fatalf("scores = %v, want none", scores)
	}
}
