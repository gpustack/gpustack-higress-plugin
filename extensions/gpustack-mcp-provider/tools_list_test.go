package main

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func allowNames(names ...string) func(string) bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return func(name string) bool { return set[name] }
}

// Filtering removes disallowed tools and leaves every other byte -- the
// response id, the kept tools' schemas -- exactly as the upstream sent them.
func TestFilterToolsListJSON(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[
		{"name":"keep","description":"d","inputSchema":{"type":"object","properties":{"q":{"type":"string"}}}},
		{"name":"drop","inputSchema":{"type":"object"}},
		{"name":"keep2","inputSchema":{"type":"object"}}
	],"nextCursor":"abc"}}`)

	out, changed, err := filterToolsListJSON(body, allowNames("keep", "keep2"))
	if err != nil {
		t.Fatalf("filterToolsListJSON: %v", err)
	}
	if !changed {
		t.Fatal("filtering did not report a change")
	}
	tools := gjson.GetBytes(out, "result.tools")
	if got := len(tools.Array()); got != 2 {
		t.Fatalf("tools = %d, want 2 (%s)", got, out)
	}
	if got := tools.Get("0.name").String(); got != "keep" {
		t.Errorf("first tool = %q, want keep", got)
	}
	if got := tools.Get("1.name").String(); got != "keep2" {
		t.Errorf("second tool = %q, want keep2", got)
	}
	if got := gjson.GetBytes(out, "result.tools.0.inputSchema.properties.q.type").String(); got != "string" {
		t.Error("the kept tool's schema did not survive")
	}
	if got := gjson.GetBytes(out, "id").Int(); got != 1 {
		t.Errorf("id = %d, want 1", got)
	}
	if got := gjson.GetBytes(out, "result.nextCursor").String(); got != "abc" {
		t.Errorf("nextCursor = %q, want abc", got)
	}
	if strings.Contains(string(out), "drop") {
		t.Error("a dropped tool survived")
	}
}

// A message without a tools array is not a tools/list response and passes
// through untouched -- including a notification or an error.
func TestFilterToolsListJSONLeavesOtherMessagesAlone(t *testing.T) {
	for _, body := range []string{
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"boom"}}`,
		`{"jsonrpc":"2.0","id":1,"result":{}}`,
		`not json`,
	} {
		out, changed, err := filterToolsListJSON([]byte(body), allowNames())
		if err != nil {
			t.Fatalf("filterToolsListJSON(%q): %v", body, err)
		}
		if changed || string(out) != body {
			t.Errorf("filterToolsListJSON(%q) = (%q, %v), want unchanged", body, out, changed)
		}
	}
}

// Filtering all tools leaves an empty array, not a missing one.
func TestFilterToolsListJSONEmptyResult(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"drop"}]}}`)
	out, changed, err := filterToolsListJSON(body, allowNames())
	if err != nil {
		t.Fatalf("filterToolsListJSON: %v", err)
	}
	if !changed {
		t.Fatal("filtering did not report a change")
	}
	if got := gjson.GetBytes(out, "result.tools").Raw; got != "[]" {
		t.Errorf("result.tools = %s, want []", got)
	}
}

// SSE events keep their non-data lines and their framing; only the tools
// payload is rewritten.
func TestFilterToolsListSSE(t *testing.T) {
	body := []byte("event: message\r\n" +
		"id: 1\r\n" +
		`data: {"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"keep"},{"name":"drop"}]}}` +
		"\r\n\r\n" +
		`data: {"jsonrpc":"2.0","method":"notifications/progress"}` +
		"\n\n")

	out, changed := filterToolsListSSE(body, allowNames("keep"))
	if !changed {
		t.Fatal("filtering did not report a change")
	}
	text := string(out)
	if !strings.Contains(text, "event: message\n") {
		t.Errorf("the event line was lost: %q", text)
	}
	if !strings.Contains(text, "id: 1\n") {
		t.Errorf("the id line was lost: %q", text)
	}
	if strings.Contains(text, "drop") {
		t.Errorf("a dropped tool survived: %q", text)
	}
	if !strings.Contains(text, "notifications/progress") {
		t.Errorf("the notification was lost: %q", text)
	}
	if !strings.Contains(text, "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"tools\":[{\"name\":\"keep\"}]}}") {
		t.Errorf("the filtered payload is wrong: %q", text)
	}
}

func TestFilterToolsListSSEWithoutTools(t *testing.T) {
	body := []byte("data: {\"jsonrpc\":\"2.0\",\"method\":\"ping\"}\n\n")
	out, changed := filterToolsListSSE(body, allowNames())
	if changed || string(out) != string(body) {
		t.Errorf("a non-tools SSE event was rewritten: %q", out)
	}
}
