package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/tidwall/gjson"
)

const tokenGroups = `{"candidates":[{"cluster":"a","targetId":"t1"},{"cluster":"b","targetId":"t2"},{"cluster":"c","targetId":"t3"}],
	"groups":[
		{"name":"short","match":{"contextTokens":{"max":1000}},"targets":["t1"]},
		{"name":"mid","match":{"contextTokens":{"min":1000,"max":4000}},"targets":["t2"]},
		{"name":"vision","match":{"hasImage":true},"targets":["t3"]},
		{"name":"novision","match":{"hasImage":false},"targets":["t1"]}
	]}`

func TestParseRouteGroupsTokenAndImage(t *testing.T) {
	groups := lbConfig(t, tokenGroups).groups
	if len(groups) != 4 {
		t.Fatalf("groups = %d, want 4", len(groups))
	}
	if groups[0].maxTokens == nil || *groups[0].maxTokens != 1000 || groups[0].minTokens != nil {
		t.Errorf("short: min=%v max=%v, want nil/1000", groups[0].minTokens, groups[0].maxTokens)
	}
	if groups[1].minTokens == nil || groups[1].maxTokens == nil || *groups[1].minTokens != 1000 || *groups[1].maxTokens != 4000 {
		t.Errorf("mid: min=%v max=%v, want 1000/4000", groups[1].minTokens, groups[1].maxTokens)
	}
	if groups[2].hasImage == nil || !*groups[2].hasImage {
		t.Errorf("vision: hasImage = %v, want true", groups[2].hasImage)
	}
	if groups[3].hasImage == nil || *groups[3].hasImage {
		t.Errorf("novision: hasImage = %v, want false", groups[3].hasImage)
	}
}

func TestEvaluateRouteGroupsTokens(t *testing.T) {
	groups := lbConfig(t, tokenGroups).groups
	match := func(m requestMeasurements) (string, bool) {
		g, ok := evaluateRouteGroups(groups, "whatever", noHeaders, m)
		if !ok {
			return "", false
		}
		return g.name, true
	}

	// No token measurement: the token groups never match (fail-open to the
	// full pool), whatever the bounds are.
	if _, ok := match(requestMeasurements{}); ok {
		t.Errorf("unmeasured request matched a token group")
	}
	// A measured zero is a real value: it is below max.
	if n, ok := match(requestMeasurements{tokens: 0, hasTokens: true}); !ok || n != "short" {
		t.Errorf("zero tokens: %q %v, want short", n, ok)
	}
	// Bounds are inclusive on both sides; groups are first-match, so the
	// overlapping value 1000 goes to "short".
	if n, _ := match(requestMeasurements{tokens: 1000, hasTokens: true}); n != "short" {
		t.Errorf("1000 tokens -> %q, want short (max inclusive)", n)
	}
	if n, _ := match(requestMeasurements{tokens: 1001, hasTokens: true}); n != "mid" {
		t.Errorf("1001 tokens -> %q, want mid", n)
	}
	if n, _ := match(requestMeasurements{tokens: 4000, hasTokens: true}); n != "mid" {
		t.Errorf("4000 tokens -> %q, want mid (max inclusive)", n)
	}
	if n, _ := match(requestMeasurements{tokens: 4001, hasTokens: true}); n != "" {
		t.Errorf("4001 tokens -> %q, want no match", n)
	}
	if n, _ := match(requestMeasurements{tokens: 999, hasTokens: true}); n != "short" {
		t.Errorf("999 tokens -> %q, want short", n)
	}
}

func TestEvaluateRouteGroupsHasImage(t *testing.T) {
	groups := lbConfig(t, tokenGroups).groups
	match := func(m requestMeasurements) (string, bool) {
		g, ok := evaluateRouteGroups(groups, "whatever", noHeaders, m)
		if !ok {
			return "", false
		}
		return g.name, true
	}
	// Absent measurement matches neither hasImage: true nor hasImage: false.
	if _, ok := match(requestMeasurements{}); ok {
		t.Errorf("unmeasured request matched an image group")
	}
	if n, ok := match(requestMeasurements{image: true, hasImage: true}); !ok || n != "vision" {
		t.Errorf("image request -> %q %v, want vision", n, ok)
	}
	if n, ok := match(requestMeasurements{image: false, hasImage: true}); !ok || n != "novision" {
		t.Errorf("no-image request -> %q %v, want novision", n, ok)
	}
}

func TestContextLengthTakesPrecedenceOverTokens(t *testing.T) {
	raw := `{"candidates":[{"cluster":"a","targetId":"t1"},{"cluster":"b","targetId":"t2"}],
		"groups":[{"name":"g","match":{"contextLength":{"min":10},"contextTokens":{"max":5}},"targets":["t1"]}]}`
	var warns []string
	warnf = func(format string, args ...interface{}) {
		warns = append(warns, fmt.Sprintf(format, args...))
	}
	defer func() { warnf = proxywasm.LogWarnf }()

	groups := lbConfig(t, raw).groups
	if len(warns) != 1 || !strings.Contains(warns[0], "contextLength (bytes) takes precedence") {
		t.Fatalf("warnings = %q, want the precedence warning once", warns)
	}
	g := groups[0]
	if g.minTokens != nil || g.maxTokens != nil || g.minLength == nil || *g.minLength != 10 {
		t.Fatalf("bytes must win: length=%v tokens=%v/%v", g.minLength, g.minTokens, g.maxTokens)
	}
	// Only the byte condition is evaluated: a request with no token
	// measurement but enough bytes matches.
	if r, ok := evaluateRouteGroups(groups, "", noHeaders, requestMeasurements{length: 10, hasLength: true}); !ok || r.name != "g" {
		t.Errorf("length 10 -> %v %v, want g", r, ok)
	}
	if _, ok := evaluateRouteGroups(groups, "", noHeaders, requestMeasurements{length: 9, hasLength: true}); ok {
		t.Errorf("length 9 matched")
	}
}

func TestParseRouteGroupsRejectsBadTokenBounds(t *testing.T) {
	for _, raw := range []string{
		`{"candidates":[{"cluster":"a","targetId":"t1"}],"groups":[{"name":"g","match":{"contextTokens":5}}]}`,
		`{"candidates":[{"cluster":"a","targetId":"t1"}],"groups":[{"name":"g","match":{"contextTokens":{"min":-1}}}]}`,
		`{"candidates":[{"cluster":"a","targetId":"t1"}],"groups":[{"name":"g","match":{"contextTokens":{"min":5,"max":1}}}]}`,
		`{"candidates":[{"cluster":"a","targetId":"t1"}],"groups":[{"name":"g","match":{"contextTokens":{"min":"5"}}}]}`,
		`{"candidates":[{"cluster":"a","targetId":"t1"}],"groups":[{"name":"g","match":{"hasImage":"true"}}]}`,
	} {
		var c Config
		if err := parseConfig(gjson.Parse(raw), &c); err == nil {
			t.Errorf("%s: want an error", raw)
		}
	}
}
