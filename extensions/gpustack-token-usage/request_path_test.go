package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// `:path` is the full request-target: the endpoint, usually a query string,
// an absolute URI when a proxy put one there, and for CONNECT an authority
// form with no leading slash. Only a real path is worth a column, and the
// query must not ride along with it.
func TestRequestPath(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"/v1/chat/completions", "/v1/chat/completions"},
		{"/v1/chat/completions?api-version=2024-06-01", "/v1/chat/completions"},
		{"/v1/embeddings?", "/v1/embeddings"},
		{"/v1/messages?beta=true&x=1", "/v1/messages"},
		{"http://example.com/v1/chat/completions", "/v1/chat/completions"},
		{"https://example.com/v1/chat/completions?api-version=2024-06-01", "/v1/chat/completions"},
		// The escaped spelling is the path as addressed: a decoded %2F
		// would read as a segment separator the caller did not send.
		{"/v1/files/a%2Fb/content", "/v1/files/a%2Fb/content"},
		{"*", ""},
		{"example.com:443", ""},
		{"", ""},
		{"?only=query", ""},
	}
	for _, c := range cases {
		if got := requestPath(c.raw); got != c.want {
			t.Errorf("requestPath(%q) = %q; want %q", c.raw, got, c.want)
		}
	}
}

// The wire shape is the contract with the server: the path as captured, and
// the key omitted entirely -- not null, not "" -- when the request had none.
func TestRequestPathOnTheWire(t *testing.T) {
	withPath := ModelUsageMetrics{Model: "m", RequestPath: optionalString("/v1/rerank")}
	b, err := json.Marshal(withPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"request_path":"/v1/rerank"`) {
		t.Errorf("captured path must be on the wire: %s", b)
	}

	noPath := ModelUsageMetrics{Model: "m", RequestPath: optionalString("")}
	b, err = json.Marshal(noPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "request_path") {
		t.Errorf("uncaptured path must be omitted: %s", b)
	}
}
