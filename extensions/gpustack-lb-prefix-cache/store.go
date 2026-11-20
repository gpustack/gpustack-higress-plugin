package main

// The per-VM prefix cache: an LRU of (candidate, block hash) entries plus the
// lookup that turns a prompt's hash chain into a matched-prefix length.
//
// The structure mirrors Kthena's ModelPrefixStore, collapsed to one LRU: in
// Kthena each pod has its own LRU of capacity 50000, here the capacity is one
// shared budget. The difference is only how memory is divided between
// instances -- eviction stays exact either way, because the reverse index is
// cleaned in the same step as the LRU entry.

import (
	"container/list"
)

type storeEntry struct {
	candidate string
	hash      uint64
}

type prefixStore struct {
	capacity int
	order    *list.List
	// index is candidate -> hash -> the LRU element. Exact (not approximate):
	// an evicted entry is removed from both structures.
	index map[string]map[uint64]*list.Element
}

func newPrefixStore(capacity int) *prefixStore {
	if capacity <= 0 {
		capacity = defaultMaxHashCacheSize
	}
	return &prefixStore{
		capacity: capacity,
		order:    list.New(),
		index:    make(map[string]map[uint64]*list.Element),
	}
}

// add records that candidateKey now holds every hash in the chain.
//
// Hashes are added **from the end to the beginning**, as Kthena does: when the
// cache is full, the oldest blocks go first, and those are the ones a later
// request is least likely to match beyond anyway.
func (s *prefixStore) add(candidateKey string, hashes []uint64) {
	if candidateKey == "" || len(hashes) == 0 {
		return
	}
	hashesOf := s.index[candidateKey]
	if hashesOf == nil {
		hashesOf = make(map[uint64]*list.Element)
		s.index[candidateKey] = hashesOf
	}

	for i := len(hashes) - 1; i >= 0; i-- {
		hash := hashes[i]
		if elem, ok := hashesOf[hash]; ok {
			s.order.MoveToFront(elem)
			continue
		}
		elem := s.order.PushFront(storeEntry{candidate: candidateKey, hash: hash})
		hashesOf[hash] = elem
		s.evictLocked()
	}
}

func (s *prefixStore) evictLocked() {
	for s.order.Len() > s.capacity {
		back := s.order.Back()
		if back == nil {
			return
		}
		entry := back.Value.(storeEntry)
		s.order.Remove(back)
		if hashesOf, ok := s.index[entry.candidate]; ok {
			delete(hashesOf, entry.hash)
			if len(hashesOf) == 0 {
				delete(s.index, entry.candidate)
			}
		}
	}
}

// matchLen is the number of leading blocks this candidate has.
//
// Walking from the last hash is what makes the chain useful: the first hash
// found proves every earlier block matched, so one lookup answers the whole
// question and the linear scan stops at the first hit.
func (s *prefixStore) matchLen(candidateKey string, hashes []uint64) int {
	hashesOf := s.index[candidateKey]
	if hashesOf == nil || len(hashes) == 0 {
		return 0
	}
	for i := len(hashes) - 1; i >= 0; i-- {
		if _, ok := hashesOf[hashes[i]]; ok {
			return i + 1
		}
	}
	return 0
}

// prefixScores emits matchLen/total for every candidate with a non-zero match.
//
// The map is keyed by Candidate.Key() and only contains hits; a candidate
// absent from it scores 0 in this entry, which is exactly the "scores a
// subset" shape the wire contract allows. No L1 normalisation here -- the
// finisher does that uniformly.
func prefixScores(s *prefixStore, hashes []uint64, cands []candidate) map[string]float64 {
	total := len(hashes)
	if total == 0 {
		return nil
	}
	scores := make(map[string]float64, len(cands))
	for i := range cands {
		key := cands[i].Key()
		if matched := s.matchLen(key, hashes); matched > 0 {
			scores[key] = float64(matched) / float64(total)
		}
	}
	return scores
}
