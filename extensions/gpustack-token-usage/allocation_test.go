package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRequestContentAllocationBudget(t *testing.T) {
	body := []byte(`{"messages":[{"content":[{"type":"text","text":"describe"},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,` +
		strings.Repeat("A", 4<<20) + `"}}]}]}`)
	var count int64
	result := testing.Benchmark(func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			count = extractRequestContentBytes(body)
		}
	})
	if count != int64(len("describe")) {
		t.Fatalf("counted %d text bytes, want %d", count, len("describe"))
	}
	const budget = 64 << 10
	if allocated := result.AllocedBytesPerOp(); allocated > budget {
		t.Fatalf("allocated %d bytes per request, budget %d", allocated, budget)
	}
	t.Logf("allocated %d bytes per request", result.AllocedBytesPerOp())
}

func TestFragmentedSSEAllocationBudget(t *testing.T) {
	const payloadSize = 256 << 10
	const chunkSize = 2 << 10
	event := []byte("event: response.completed\ndata: {\"text\":\"" +
		strings.Repeat("A", payloadSize) + "\"}")

	check := func(t *testing.T, replay func() []byte) {
		t.Helper()
		var received []byte
		result := testing.Benchmark(func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				received = replay()
			}
		})
		if !bytes.Equal(received, event) {
			t.Fatal("reassembled event differs from the original bytes")
		}
		const budget = 8 * payloadSize
		if allocated := result.AllocedBytesPerOp(); allocated > budget {
			t.Fatalf("allocated %d bytes per event, budget %d", allocated, budget)
		}
		t.Logf("allocated %d bytes per event", result.AllocedBytesPerOp())
	}

	t.Run("raw framer", func(t *testing.T) {
		check(t, func() []byte {
			var framer sseStreamBufferer
			var complete []byte
			for start := 0; start < len(event); start += chunkSize {
				end := min(start+chunkSize, len(event))
				_, complete, _ = framer.feed(event[start:end], end == len(event), len(event))
			}
			return complete
		})
	})
	t.Run("usage event merge", func(t *testing.T) {
		check(t, func() []byte {
			var complete, buffered []byte
			for start := 0; start < len(event); start += chunkSize {
				end := min(start+chunkSize, len(event))
				complete, buffered = mergeSSEEventState(buffered, event[start:end])
			}
			return complete
		})
	})
}

func TestRawFramerOwnsPendingInput(t *testing.T) {
	var framer sseStreamBufferer
	first := []byte(`data: {"text":"hello`)
	pre, complete, post := framer.feed(first, false, 1024)
	if len(pre)+len(complete)+len(post) != 0 {
		t.Fatal("an incomplete event was emitted")
	}
	// The caller may reuse its callback buffer after feed returns.
	clear(first)
	pre, complete, post = framer.feed([]byte(` world"}`), true, 1024)
	if len(pre)+len(post) != 0 || string(complete) != `data: {"text":"hello world"}` {
		t.Fatalf("unexpected reassembled event: %q", complete)
	}
}
