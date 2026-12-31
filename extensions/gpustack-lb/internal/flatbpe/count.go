// Package flatbpe counts ordinary o200k_base tokens using immutable vocabulary
// data. The scanner and BPE merge follow GPUStack's flatbpe implementation.
package flatbpe

import (
	_ "embed"
	"encoding/binary"
	"math"
	"sort"
)

// Each little-endian pair stores a byte offset and rank. The last pair
// gives the end of the final token. Token bytes follow in sorted order.
//
//go:embed o200k.bin
var table string

func offset(i int) int   { return int(binary.LittleEndian.Uint32([]byte(table[i*8 : i*8+4]))) }
func token(i int) string { return table[offset(i):offset(i+1)] }
func rank(key string) (int, bool) {
	n := offset(0)/8 - 1
	i := sort.Search(n, func(i int) bool { return token(i) >= key })
	if i == n || token(i) != key {
		return 0, false
	}
	return int(binary.LittleEndian.Uint32([]byte(table[i*8+4 : i*8+8]))), true
}

// Count stops at limit. A very long single piece would require quadratic
// merge work, so leave the prompt unmeasured and use the long branch.
func Count(text string, limit int64) (n int64, ok bool) {
	var scratch [][2]int
	ok = true
	ForEachPiece(text, func(piece string) bool {
		if len(piece) > 1024 {
			ok = false
			return false
		}
		if _, found := rank(piece); found {
			n++
		} else {
			if cap(scratch) < len(piece)+1 {
				scratch = make([][2]int, len(piece)+1)
			}
			n += int64(countMerged(piece, scratch[:len(piece)+1]))
		}
		return n < limit
	})
	return
}

func countMerged(piece string, parts [][2]int) int {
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
	return len(parts) - 1
}
