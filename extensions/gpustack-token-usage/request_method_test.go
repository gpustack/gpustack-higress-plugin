package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// The method rides the wire beside the path and in one form: whatever the
// caller sent is upper-cased at capture, so `post` and `POST` are the same
// value to the server and to a filter on it.
func TestRequestMethodOnTheWire(t *testing.T) {
	withMethod := ModelUsageMetrics{
		Model:         "m",
		RequestPath:   optionalString("/v1/rerank"),
		RequestMethod: optionalString("POST"),
	}
	b, err := json.Marshal(withMethod)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"request_method":"POST"`) {
		t.Errorf("captured method must be on the wire: %s", b)
	}

	noMethod := ModelUsageMetrics{Model: "m", RequestMethod: optionalString("")}
	b, err = json.Marshal(noMethod)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "request_method") {
		t.Errorf("uncaptured method must be omitted: %s", b)
	}
}
