// Command gen flattens the embedded o200k_base rank file into the three
// static tables flatbpe searches at run time: the vocabulary's token bytes
// concatenated in sorted order, an offsets array delimiting them, and the
// rank of each. Everything is statically initialised data -- no map to build,
// nothing to decompress, nothing on the heap -- which is the whole point: the
// map-based load cost ~420 ms and ~65 MB per wasm VM.
//
//go:generate go run ./gen

// Package flatbpe is a BPE encoder whose vocabulary is static data rather
// than a heap structure.
//
// The vendored tiktoken (../tiktoken) keeps the ranks in a map[string]int:
// loading it means decompressing the rank file and inserting 200k entries,
// ~420 ms and ~65 MB per wasm VM, repeated by every worker VM and again on
// every VM rebuild. This package embeds the same vocabulary as three arrays
// in the binary's data segment -- token bytes sorted, an offsets table, a
// ranks table -- so there is nothing to build: the "load" is a pointer into
// data the runtime already mapped, and a rank lookup is a binary search over
// the offsets. The pre-tokeniser is a hand-written scanner that reproduces
// the o200k_base pattern's backtracking order exactly, so no regex engine
// is compiled either.
//
// Scope: EncodeOrdinary only (the estimator never handles special tokens),
// one vocabulary. Equivalence with the vendored implementation is a test
// (flatbpe_test.go), which keeps the map-based loader as the oracle.
package flatbpe

import (
	_ "embed"
	"errors"
)

// O200KBase names the one vocabulary compiled in. Mirrors tiktoken.O200KBase
// so tokenizer.Encoding values need no translation.
const O200KBase = "o200k_base"

// tokensBlob holds every token's bytes back to back in ascending byte order;
// tokenOffsets delimits them. A string, not a []byte: it is read-only and a
// string embed is a plain data-segment symbol with no initialisation code.
//
//go:embed tokens.bin
var tokensBlob string

// ErrUnknownEncoding is what New returns for a name this package does not
// carry tables for. Not a silent fallback: the whole point of choosing a
// vocabulary is that the counts differ.
var ErrUnknownEncoding = errors.New("unknown encoding")

// BPE is an encoder over the compiled-in tables. It carries no state beyond
// its name, so New is O(1) and allocates nothing.
type BPE struct {
	name string
}

// New returns the encoder for name. Only O200KBase is compiled in.
func New(name string) (*BPE, error) {
	if name != O200KBase {
		return nil, ErrUnknownEncoding
	}
	return &BPE{name: name}, nil
}

// Name is the vocabulary the encoder was built for.
func (b *BPE) Name() string { return b.name }

// compareKey orders key against the i-th token's bytes without allocating:
// the token stays a slice of the embedded blob.
func compareKey(i int, key string) int {
	start, end := tokenOffsets[i], tokenOffsets[i+1]
	n := int(end - start)
	if len(key) < n {
		n = len(key)
	}
	for k := 0; k < n; k++ {
		c := tokensBlob[int(start)+k]
		d := key[k]
		if c != d {
			if c < d {
				return -1
			}
			return 1
		}
	}
	switch {
	case int(end-start) == len(key):
		return 0
	case int(end-start) < len(key):
		return -1
	default:
		return 1
	}
}

// rank is the merge rank of key, the way the map lookup was: found or not.
// rank takes a string so that a sub-slice of the text is a view, not a copy.
func rank(key string) (int, bool) {
	lo, hi := 0, vocabSize
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		switch c := compareKey(mid, key); {
		case c == 0:
			return int(tokenRanks[mid]), true
		case c < 0:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return 0, false
}
