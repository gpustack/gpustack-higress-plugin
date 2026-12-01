package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// A wrong status_code would be read downstream as a specific failure class
// (429 vs 500 vs no-response), so both directions matter: a real code must
// survive, and anything that is not one must be omitted rather than coerced.
func TestParseStatusCode(t *testing.T) {
	cases := []struct {
		status string
		want   int
		ok     bool
	}{
		{"200", 200, true},
		{"429", 429, true},
		{"503", 503, true},
		{"100", 100, true},
		{"599", 599, true},
		{"", 0, false},
		{"0", 0, false},
		{"99", 0, false},
		{"600", 0, false},
		{"2xx", 0, false},
		{"-1", 0, false},
	}
	for _, c := range cases {
		got, ok := parseStatusCode(c.status)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("parseStatusCode(%q) = %d, %v; want %d, %v", c.status, got, ok, c.want, c.ok)
		}
	}
}

func TestUpstreamStatusCode(t *testing.T) {
	// Regression: an upstream reset before headers / a response timeout makes
	// Envoy synthesise a 503/504 local reply after the connection was opened,
	// so upstream.address is set and the row IS reported. That code is not
	// the upstream's and must not be captured -- absent + completed=false is
	// the "no upstream response" signal, 503 would read as an upstream error.
	for _, status := range []string{"503", "504", "200"} {
		if code, ok := upstreamStatusCode(false, status); ok || code != 0 {
			t.Errorf("local reply %q must not be captured, got %d, %v", status, code, ok)
		}
	}
	if code, ok := upstreamStatusCode(true, "429"); !ok || code != 429 {
		t.Errorf("via_upstream 429: got %d, %v", code, ok)
	}
	if _, ok := upstreamStatusCode(true, "garbage"); ok {
		t.Error("via_upstream with unparseable status must be omitted")
	}
}

// The wire shape is the contract with the server: present as a JSON number
// when captured, absent entirely (not 0) when the context has no value.
func TestStatusCodeOnTheWire(t *testing.T) {
	withCode := ModelUsageMetrics{Model: "m", StatusCode: optionalInt(429)}
	b, err := json.Marshal(withCode)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"status_code":429`) {
		t.Errorf("captured status must be on the wire: %s", b)
	}

	// A context that never saw response headers yields nil for any value
	// shape, and the key is omitted rather than emitted as 0 or null.
	for _, v := range []any{nil, "", int64(200), "200"} {
		if optionalInt(v) != nil {
			t.Errorf("optionalInt(%#v) must be nil", v)
		}
	}
	noCode := ModelUsageMetrics{Model: "m", StatusCode: optionalInt(nil)}
	b, err = json.Marshal(noCode)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "status_code") {
		t.Errorf("uncaptured status must be omitted: %s", b)
	}
	if (ModelUsageMetrics{}).StatusCode != nil || optionalInt(200) == nil || *optionalInt(200) != 200 {
		t.Error("optionalInt round trip")
	}
}
