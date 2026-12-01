package flatbpe

import (
	"errors"
	"math"
)

// MaxPieceBytes bounds one pre-token piece. The merge loop below is
// quadratic in the piece -- every merge rescans the remaining parts and
// shifts the suffix -- and the o200k pattern does not bound a word: a run of
// one letter is a single piece however long, so a crafted 4 MiB prompt would
// hold the Envoy worker for minutes. Real pieces are well under a hundred
// bytes; past this the count is refused (ErrPieceTooLarge), which the
// callers turn into "not measured" rather than a wrong number or a stall.
const MaxPieceBytes = 1024

// ErrPieceTooLarge is returned by EncodeBounded for a piece over
// MaxPieceBytes.
var ErrPieceTooLarge = errors.New("piece too large to encode")

// EncodeBounded is EncodeOrdinary with the per-piece bound enforced.
func (b *BPE) EncodeBounded(text string) ([]int, error) {
	ret, tooLarge := encode(text, true)
	if tooLarge {
		return nil, ErrPieceTooLarge
	}
	return ret, nil
}

// EncodeOrdinary returns the BPE token ids of text, special tokens treated
// as ordinary text. It is the vendored tiktoken's EncodeOrdinary with the
// map replaced by the flat tables and the regex pre-tokeniser by the
// scanner in pretokenize.go; the merge algorithm is kept step for step so
// the ids are identical, which the equivalence test checks. Unbounded: for
// the oracle comparison and benchmarks; the estimator goes through
// EncodeBounded.
func (b *BPE) EncodeOrdinary(text string) []int {
	ret, _ := encode(text, false)
	return ret
}

// Encode is EncodeOrdinary: special tokens are not recognised, which is
// what the estimator wants (a prompt that quotes "<|endoftext|>" is text).
func (b *BPE) Encode(text string) []int { return b.EncodeOrdinary(text) }

func encode(text string, bounded bool) (ret []int, tooLarge bool) {
	ret = []int{}
	ForEachPiece(text, func(piece string) bool {
		if bounded && len(piece) > MaxPieceBytes {
			tooLarge = true
			return false // stop: the count is refused anyway
		}
		if r, ok := rank(piece); ok {
			ret = append(ret, r)
			return true
		}
		ret = append(ret, bytePairEncode(piece)...)
		return true
	})
	return ret, tooLarge
}

// scratch backs bytePairEncode's parts (see there).
var scratch [][2]int

// bytePairEncode is tiktoken's: the lowest-rank adjacent pair merges first,
// ties going to the leftmost, until no adjacent pair is a token. Every
// single byte is a token in this vocabulary, so the result is never empty
// for a non-empty piece.
func bytePairEncode(piece string) []int {
	if len(piece) == 1 {
		r, _ := rank(piece)
		return []int{r}
	}
	// Reused across calls: the VM is single-threaded and the parts are dead
	// once the ids are out, so a per-piece allocation would only be garbage.
	// Grown once to the largest piece seen (<= MaxPieceBytes on the bounded
	// path) and kept.
	if cap(scratch) < len(piece)+1 {
		scratch = make([][2]int, len(piece)+1)
	}
	parts := scratch[:len(piece)+1]
	for i := range parts {
		parts[i][0], parts[i][1] = i, math.MaxInt
	}
	getRank := func(startIdx, skip int) int {
		if startIdx+skip+2 < len(parts) {
			if r, ok := rank(piece[parts[startIdx][0]:parts[startIdx+skip+2][0]]); ok {
				return r
			}
		}
		return -1
	}
	for i := 0; i < len(parts)-2; i++ {
		if r := getRank(i, 0); r >= 0 {
			parts[i][1] = r
		}
	}
	for len(parts) > 1 {
		minRank, minIdx := math.MaxInt, -1
		for i := 0; i < len(parts)-1; i++ {
			if parts[i][1] < minRank {
				minRank, minIdx = parts[i][1], i
			}
		}
		if minRank >= math.MaxInt {
			break
		}
		i := minIdx
		if r := getRank(i, 1); r >= 0 {
			parts[i][1] = r
		} else {
			parts[i][1] = math.MaxInt
		}
		if i > 0 {
			if r := getRank(i-1, 1); r >= 0 {
				parts[i-1][1] = r
			} else {
				parts[i-1][1] = math.MaxInt
			}
		}
		parts = append(parts[:i+1], parts[i+2:]...)
	}
	out := make([]int, len(parts)-1)
	for i := range out {
		r, _ := rank(piece[parts[i][0]:parts[i+1][0]])
		out[i] = r
	}
	return out
}
