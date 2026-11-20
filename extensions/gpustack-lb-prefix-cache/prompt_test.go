package main

import (
	"testing"
)

func TestPromptFromChatMessages(t *testing.T) {
	body := []byte(`{"model":"x","messages":[
		{"role":"system","content":"be brief"},
		{"role":"user","content":"hello"}
	]}`)
	got := promptFromBody(body)
	want := "<|im_start|>system\nbe brief<|im_end|>\n<|im_start|>user\nhello<|im_end|>\n"
	if got != want {
		t.Fatalf("prompt = %q, want %q", got, want)
	}
}

func TestPromptFromContentParts(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":[
		{"type":"text","text":"alpha"},
		{"type":"image_url","image_url":{"url":"data:..."}},
		{"type":"text","text":" beta"}
	]}]}`)
	got := promptFromBody(body)
	want := "<|im_start|>user\nalpha beta<|im_end|>\n"
	if got != want {
		t.Fatalf("prompt = %q, want %q", got, want)
	}
}

func TestPromptFromCompletionsString(t *testing.T) {
	if got := promptFromBody([]byte(`{"prompt":"once upon a time"}`)); got != "once upon a time" {
		t.Fatalf("prompt = %q", got)
	}
}

func TestPromptFromCompletionsArray(t *testing.T) {
	if got := promptFromBody([]byte(`{"prompt":["a","b"]}`)); got != "ab" {
		t.Fatalf("prompt = %q", got)
	}
}

func TestPromptFromResponsesInput(t *testing.T) {
	body := []byte(`{"input":[{"type":"message","content":[{"type":"text","text":"hi"}]}]}`)
	if got := promptFromBody(body); got != "hi" {
		t.Fatalf("prompt = %q", got)
	}
}

func TestPromptFromBodyWithoutTextAbstains(t *testing.T) {
	for _, body := range []string{
		`{}`,
		`{"prompt":["x",1]}`,
		`{"messages":[{"role":"user","content":[{"type":"image_url"}]}]}`,
	} {
		if got := promptFromBody([]byte(body)); got != "" {
			t.Errorf("promptFromBody(%s) = %q, want empty", body, got)
		}
	}
}

// The fixed vector pins the chain: xxhash(model="m") seeded, then each block
// hashed together with the decimal representation of the previous hash.
func TestHashPromptVector(t *testing.T) {
	hashes := hashPrompt("m", "abcdefgh", 4, 128)
	want := []uint64{9678452166703877957, 300360551379483}
	if len(hashes) != len(want) {
		t.Fatalf("got %d hashes, want %d", len(hashes), len(want))
	}
	for i := range want {
		if hashes[i] != want[i] {
			t.Errorf("hash[%d] = %d, want %d", i, hashes[i], want[i])
		}
	}
}

func TestHashPromptIsModelScoped(t *testing.T) {
	a := hashPrompt("model-a", "same prompt", 64, 128)
	b := hashPrompt("model-b", "same prompt", 64, 128)
	if len(a) == 0 || len(b) == 0 {
		t.Fatal("expected hashes")
	}
	if a[0] == b[0] {
		t.Fatalf("different models produced the same seed hash %d", a[0])
	}
}

// Blocks after a shared, block-aligned prefix must be identical -- that is the
// property matching relies on.
func TestHashPromptSharesAlignedPrefix(t *testing.T) {
	short := hashPrompt("m", "abcdefgh", 4, 128)
	long := hashPrompt("m", "abcdefghij", 4, 128)
	if len(short) != 2 || len(long) != 3 {
		t.Fatalf("unexpected block counts: %d, %d", len(short), len(long))
	}
	if short[0] != long[0] || short[1] != long[1] {
		t.Fatalf("aligned prefix hashes differ: %v vs %v", short[:2], long[:2])
	}
	if short[1] == long[2] {
		t.Fatal("the extra block must change the chain")
	}
}

func TestHashPromptCapsBlockCount(t *testing.T) {
	hashes := hashPrompt("m", "abcdefghijklmnop", 4, 2)
	if len(hashes) != 2 {
		t.Fatalf("got %d hashes, want the cap of 2", len(hashes))
	}
}

func TestHashPromptEmptyOrInvalid(t *testing.T) {
	for _, tc := range []struct {
		prompt    string
		blockSize int
		maxBlocks int
	}{
		{"", 64, 128},
		{"prompt", 0, 128},
		{"prompt", 64, 0},
	} {
		if hashes := hashPrompt("m", tc.prompt, tc.blockSize, tc.maxBlocks); len(hashes) != 0 {
			t.Errorf("hashPrompt(%q, %d, %d) = %v, want none", tc.prompt, tc.blockSize, tc.maxBlocks, hashes)
		}
	}
}
