package main

import "testing"

func TestDecodeChosen(t *testing.T) {
	// The finisher JSON-encodes the key because a candidate key with a
	// targetId contains NUL, which a raw property value does not carry.
	if got := decodeChosen([]byte(`"outbound|80||model-1-10.static\u00006"`)); got != "outbound|80||model-1-10.static\x006" {
		t.Fatalf("decoded = %q", got)
	}
	// A plain string is accepted for compatibility with an older finisher.
	if got := decodeChosen([]byte("outbound|80||model-1-10.static")); got != "outbound|80||model-1-10.static" {
		t.Fatalf("fallback = %q", got)
	}
	if got := decodeChosen(nil); got != "" {
		t.Fatalf("empty = %q", got)
	}
}
