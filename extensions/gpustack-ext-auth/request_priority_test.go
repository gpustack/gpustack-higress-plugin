// GPUStack-local tests (no upstream counterpart): the request-priority
// header that ai-proxy translates per backend (gpustack/gpustack#6739).

package main

import (
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

// priorityConfigJSON has one key and one ref carrying a priority, one of
// each without, one key below the baseline, and one whose priority is out
// of range on either side.
const priorityConfigJSON = `{
  "local_auth": {
    "enabled": true,
    "keys": {
      "with":    {"digest": "sha256$aa$bb", "user_id": 7, "priority": 20},
      "without": {"digest": "sha256$cc$dd", "user_id": 9},
      "null":    {"digest": "sha256$ee$ff", "user_id": 10, "priority": null},
      "junk":    {"digest": "sha256$11$22", "user_id": 11, "priority": "20"},
      "huge":    {"digest": "sha256$33$44", "user_id": 12, "priority": 2147483648},
      "tooLow":  {"digest": "sha256$55$66", "user_id": 13, "priority": -2147483649},
      "below":   {"digest": "sha256$aa$bc", "user_id": 17, "priority": -1},
      "frac":     {"digest": "sha256$66$77", "user_id": 15, "priority": 1.9},
      "negfrac":  {"digest": "sha256$77$99", "user_id": 16, "priority": -0.5},
      "expired": {"digest": "sha256$77$88", "user_id": 14, "priority": 5, "exp": 1000}
    },
    "refs": {
      "58": {"priority": 5},
      "77": {},
      "88": {"priority": null}
    }
  },
  "route_match_regexes": ["^ns/ai-route-route-"]
}`

func priorityConfig(t *testing.T) PluginConfig {
	t.Helper()
	var config PluginConfig
	if err := parseGlobalConfig(gjson.Parse(priorityConfigJSON), &config); err != nil {
		t.Fatalf("parseGlobalConfig: %v", err)
	}
	return config
}

func int64p(v int64) *int64 { return &v }

// The published value is copied verbatim when it is an int32, negative
// included; everything else -- absent, null, a string, out of range on
// either side -- is "not configured", never an error and never a clipped
// value.
func TestParsePriority(t *testing.T) {
	config := priorityConfig(t)

	cases := []struct {
		accessKey string
		want      *int64
	}{
		{"with", int64p(20)},
		{"without", nil},
		{"null", nil},
		{"junk", nil},
		{"huge", nil},
		{"tooLow", nil},
		{"below", int64p(-1)},
		// gjson's Number includes fractions and Int() truncates them; the
		// literal itself must be an integer.
		{"frac", nil},
		{"negfrac", nil},
	}
	for _, c := range cases {
		got := config.LocalAuth.Keys[c.accessKey].Priority
		switch {
		case c.want == nil && got != nil:
			t.Errorf("keys[%s].priority = %d, want unset", c.accessKey, *got)
		case c.want != nil && got == nil:
			t.Errorf("keys[%s].priority unset, want %d", c.accessKey, *c.want)
		case c.want != nil && *got != *c.want:
			t.Errorf("keys[%s].priority = %d, want %d", c.accessKey, *got, *c.want)
		}
	}

	refs := config.LocalAuth.Refs
	if v := refs["58"].Priority; v == nil || *v != 5 {
		t.Errorf("refs[58].priority = %v, want 5", v)
	}
	if v := refs["77"].Priority; v != nil {
		t.Errorf("refs[77].priority = %d, want unset", *v)
	}
	if v := refs["88"].Priority; v != nil {
		t.Errorf("refs[88].priority = %d, want unset", *v)
	}

	// The full range is inclusive at both ends.
	for raw, want := range map[string]int64{
		"2147483647":  requestPriorityMax,
		"-2147483647": -requestPriorityMax,
	} {
		var edge PluginConfig
		if err := parseGlobalConfig(gjson.Parse(`{"local_auth":{"keys":{"edge":{"digest":"x","priority":`+raw+`}}}}`), &edge); err != nil {
			t.Fatalf("parseGlobalConfig(%s): %v", raw, err)
		}
		if v := edge.LocalAuth.Keys["edge"].Priority; v == nil || *v != want {
			t.Errorf("priority %s = %v, want %d", raw, v, want)
		}
	}
}

// The lookup answers for both identity forms, and only for a live key that
// carries a value.
func TestLocalAuthPriority(t *testing.T) {
	config := priorityConfig(t)
	now := markerNow()

	cases := []struct {
		name string
		id   identity
		want int64
		ok   bool
	}{
		{"key with priority", identity{State: identityResolved, AccessKey: "with"}, 20, true},
		{"key below the baseline", identity{State: identityResolved, AccessKey: "below"}, -1, true},
		{"ref with priority", identity{State: identityResolved, Ref: "58"}, 5, true},
		{"key without priority", identity{State: identityResolved, AccessKey: "without"}, 0, false},
		{"ref without priority", identity{State: identityResolved, Ref: "77"}, 0, false},
		{"ref with null priority", identity{State: identityResolved, Ref: "88"}, 0, false},
		{"unknown key", identity{State: identityResolved, AccessKey: "nope"}, 0, false},
		{"unknown ref", identity{State: identityResolved, Ref: "nope"}, 0, false},
		{"anonymous", identity{State: identityResolved, Anonymous: true}, 0, false},
		{"unresolved", identity{State: identityUnresolved}, 0, false},
		{"expired key", identity{State: identityResolved, AccessKey: "expired"}, 0, false},
	}
	for _, c := range cases {
		got, ok := config.LocalAuth.priority(c.id, now)
		if ok != c.ok || got != c.want {
			t.Errorf("%s: priority = (%d, %v), want (%d, %v)", c.name, got, ok, c.want, c.ok)
		}
	}

	// An expired entry's priority is honoured one second before expiry and
	// not at it.
	id := identity{State: identityResolved, AccessKey: "expired"}
	if _, ok := config.LocalAuth.priority(id, time.Unix(999, 0)); !ok {
		t.Error("a key one second before expiry lost its priority")
	}
	if _, ok := config.LocalAuth.priority(id, time.Unix(1000, 0)); ok {
		t.Error("a key at its expiry kept its priority")
	}
}

// The header value is the decimal priority: the caller's own when it has one,
// otherwise the configured default -- except where the server already said.
func TestRequestPriority(t *testing.T) {
	config := priorityConfig(t)
	now := markerNow()

	cases := []struct {
		name string
		id   identity
		want string
		ok   bool
	}{
		{"key", identity{State: identityResolved, Source: sourceKeys, AccessKey: "with"}, "20", true},
		{"key below the baseline", identity{State: identityResolved, Source: sourceKeys, AccessKey: "below"}, "-1", true},
		{"ref", identity{State: identityResolved, Source: sourceMarker, Ref: "58"}, "5", true},
		{"unconfigured", identity{State: identityResolved, AccessKey: "without"}, "", false},
		{"anonymous", identity{State: identityResolved, Anonymous: true}, "", false},
		{"unresolved", identity{State: identityUnresolved}, "", false},
	}
	for _, c := range cases {
		got, ok := requestPriority(config, c.id, now, false)
		if ok != c.ok || got != c.want {
			t.Errorf("%s: requestPriority = (%q, %v), want (%q, %v)", c.name, got, ok, c.want, c.ok)
		}
		// With no default configured a relayed header changes nothing.
		if got, ok := requestPriority(config, c.id, now, true); ok != c.ok || got != c.want {
			t.Errorf("%s (relayed): requestPriority = (%q, %v), want (%q, %v)", c.name, got, ok, c.want, c.ok)
		}
	}

	// With local authentication off there is no table to answer from.
	off := priorityConfig(t)
	off.LocalAuth.Enabled = false
	if _, ok := requestPriority(off, identity{State: identityResolved, AccessKey: "with"}, now, false); ok {
		t.Error("a priority was published with local_auth disabled")
	}
}

// defaultPriorityConfigJSON is priorityConfigJSON plus the default class.
const defaultPriorityConfigJSON = `{
  "local_auth": {
    "enabled": true,
    "request_priority_default": -20,
    "keys": {
      "with":    {"digest": "sha256$aa$bb", "user_id": 7, "priority": 20},
      "without": {"digest": "sha256$cc$dd", "user_id": 9},
      "null":    {"digest": "sha256$ee$ff", "user_id": 10, "priority": null},
      "junk":    {"digest": "sha256$11$22", "user_id": 11, "priority": "20"},
      "expired": {"digest": "sha256$77$88", "user_id": 14, "priority": 5, "exp": 1000}
    },
    "refs": {
      "58": {"priority": 5},
      "77": {}
    }
  },
  "route_match_regexes": ["^ns/ai-route-route-"]
}`

func defaultPriorityConfig(t *testing.T) PluginConfig {
	t.Helper()
	var config PluginConfig
	if err := parseGlobalConfig(gjson.Parse(defaultPriorityConfigJSON), &config); err != nil {
		t.Fatalf("parseGlobalConfig: %v", err)
	}
	if v := config.LocalAuth.RequestPriorityDefault; v == nil || *v != -20 {
		t.Fatalf("request_priority_default = %v, want -20", v)
	}
	return config
}

// A configured default is what every caller without a priority of its own
// runs at: an entry with none, a server response without the header, an
// anonymous caller on a public route. A caller's own value is untouched, and
// the server's relayed header outranks the default even when they differ.
func TestRequestPriorityFallsBackToDefault(t *testing.T) {
	config := defaultPriorityConfig(t)
	now := markerNow()

	cases := []struct {
		name    string
		id      identity
		relayed bool
		want    string
		ok      bool
	}{
		{"key with priority keeps it", identity{State: identityResolved, AccessKey: "with"}, false, "20", true},
		{"key with priority over a relayed header", identity{State: identityResolved, AccessKey: "with"}, true, "20", true},
		{"key without priority", identity{State: identityResolved, AccessKey: "without"}, false, "-20", true},
		{"key with null priority", identity{State: identityResolved, AccessKey: "null"}, false, "-20", true},
		{"key with junk priority", identity{State: identityResolved, AccessKey: "junk"}, false, "-20", true},
		{"ref without priority", identity{State: identityResolved, Ref: "77"}, false, "-20", true},
		{"expired key", identity{State: identityResolved, AccessKey: "expired"}, false, "-20", true},
		{"unknown key", identity{State: identityResolved, AccessKey: "nope"}, false, "-20", true},
		{"anonymous", identity{State: identityResolved, Source: sourceAnonymous, Anonymous: true}, false, "-20", true},
		{"server named nobody and said nothing", identity{State: identityUnresolved}, false, "-20", true},
		{"server said it", identity{State: identityUnresolved}, true, "", false},
		{"server said it for a key without priority", identity{State: identityResolved, AccessKey: "without"}, true, "", false},
	}
	for _, c := range cases {
		got, ok := requestPriority(config, c.id, now, c.relayed)
		if ok != c.ok || got != c.want {
			t.Errorf("%s: requestPriority = (%q, %v), want (%q, %v)", c.name, got, ok, c.want, c.ok)
		}
	}

	// The fallback is switched off with everything else: the kill switch
	// restores the old behaviour whole, not mostly.
	off := defaultPriorityConfig(t)
	off.LocalAuth.Enabled = false
	for _, id := range []identity{
		{State: identityResolved, Anonymous: true},
		{State: identityUnresolved},
		{State: identityResolved, AccessKey: "without"},
	} {
		if _, ok := requestPriority(off, id, now, false); ok {
			t.Errorf("the default was published with local_auth disabled for %v", id)
		}
	}
}

// A rule inherits the global default, can turn it off with null, and can
// set its own -- without reaching into the global value.
func TestRequestPriorityDefaultOverride(t *testing.T) {
	var global PluginConfig
	if err := parseGlobalConfig(gjson.Parse(`{"local_auth":{"enabled":true,"request_priority_default":-20}}`), &global); err != nil {
		t.Fatalf("parseGlobalConfig: %v", err)
	}
	anon := identity{State: identityResolved, Anonymous: true}

	var inherit PluginConfig
	if err := parseOverrideRuleConfig(gjson.Parse(`{"access_policy":"public"}`), global, &inherit); err != nil {
		t.Fatalf("parseOverrideRuleConfig: %v", err)
	}
	if got, ok := requestPriority(inherit, anon, markerNow(), false); !ok || got != "-20" {
		t.Errorf("a rule that redeclares nothing got (%q, %v), want the inherited default", got, ok)
	}

	var off PluginConfig
	if err := parseOverrideRuleConfig(gjson.Parse(`{"local_auth":{"request_priority_default":null}}`), global, &off); err != nil {
		t.Fatalf("parseOverrideRuleConfig: %v", err)
	}
	if got, ok := requestPriority(off, anon, markerNow(), false); ok {
		t.Errorf("an explicit null did not switch the default off: got %q", got)
	}

	var own PluginConfig
	if err := parseOverrideRuleConfig(gjson.Parse(`{"local_auth":{"request_priority_default":5}}`), global, &own); err != nil {
		t.Fatalf("parseOverrideRuleConfig: %v", err)
	}
	if got, ok := requestPriority(own, anon, markerNow(), false); !ok || got != "5" {
		t.Errorf("a rule's own default got (%q, %v), want 5", got, ok)
	}
	if v := global.LocalAuth.RequestPriorityDefault; v == nil || *v != -20 {
		t.Errorf("the global default was mutated through a rule: %v", v)
	}
}

// request_priority_default is held to the same contract as a table entry's
// priority -- a plain 32-bit integer, negative and zero included -- and an
// unreadable one is "not set" plus a flag, never an error.
func TestParseRequestPriorityDefault(t *testing.T) {
	cases := []struct {
		raw     string
		want    *int64
		invalid bool
	}{
		{`"request_priority_default": 20`, int64p(20), false},
		{`"request_priority_default": -20`, int64p(-20), false},
		{`"request_priority_default": 0`, int64p(0), false},
		{`"request_priority_default": 2147483647`, int64p(requestPriorityMax), false},
		{`"request_priority_default": -2147483647`, int64p(-requestPriorityMax), false},
		{``, nil, false},
		{`"request_priority_default": null`, nil, false},
		{`"request_priority_default": "20"`, nil, true},
		{`"request_priority_default": 1.5`, nil, true},
		{`"request_priority_default": -0.5`, nil, true},
		{`"request_priority_default": 20.0`, nil, true},
		{`"request_priority_default": 2147483648`, nil, true},
		{`"request_priority_default": -2147483648`, nil, true},
		{`"request_priority_default": true`, nil, true},
		{`"request_priority_default": [20]`, nil, true},
	}
	for _, c := range cases {
		t.Run(c.raw, func(t *testing.T) {
			var config PluginConfig
			if err := parseGlobalConfig(gjson.Parse(`{"local_auth":{`+c.raw+`}}`), &config); err != nil {
				t.Fatalf("parseGlobalConfig: %v", err)
			}
			got := config.LocalAuth.RequestPriorityDefault
			switch {
			case c.want == nil && got != nil:
				t.Errorf("request_priority_default = %d, want unset", *got)
			case c.want != nil && got == nil:
				t.Errorf("request_priority_default unset, want %d", *c.want)
			case c.want != nil && *got != *c.want:
				t.Errorf("request_priority_default = %d, want %d", *got, *c.want)
			}
			if config.LocalAuth.RequestPriorityDefaultInvalid != c.invalid {
				t.Errorf("RequestPriorityDefaultInvalid = %v, want %v",
					config.LocalAuth.RequestPriorityDefaultInvalid, c.invalid)
			}
		})
	}
}

// A client must not be able to hand the authorization call a priority of its
// own choosing, whatever the allowed_headers matcher admits.
func TestBuildAuthzRequestHeadersDropsClientSuppliedPriority(t *testing.T) {
	config := testConfig(t)
	config.Authz.AllowedHeaders = mustHeaderMatcher(t, `[{"prefix":"x-"}]`)

	got := buildAuthzRequestHeaders(config, testRequestInfo, [][2]string{
		{headerRequestPriority, "2147483647"},
		{"x-higress-llm-model", "my-org/qwen3-8b"},
	}, identity{State: identityUnresolved}, testConn)

	if v := got.Get(headerRequestPriority); v != "" {
		t.Fatalf("a client-supplied priority reached the authorization call: %q", v)
	}
}

// The server's own priority header travels to the upstream request without
// being declared, like the marker: when the identity was the server's to name
// there is no table entry to read a value from, so this is the only source.
func TestRelayResponseHeaderCarriesTheServerPriority(t *testing.T) {
	config := testConfig(t)
	config.Authz.AllowedUpstreamHeaders = nil

	if !relayResponseHeader(config, "X-GpuStack-Request-Priority") {
		t.Error("the server's priority header was not relayed")
	}
	// Nothing else is let through by the unconditional rule.
	if relayResponseHeader(config, "x-something-else") {
		t.Error("an unrelated response header was relayed")
	}

	// The value is held to the table's contract: it travels undeclared, so a
	// malformed one is dropped here instead of reaching ai-proxy.
	for _, c := range []struct {
		value string
		want  bool
	}{
		{"20", true}, {"2147483647", true}, {"-1", true}, {"-2147483647", true},
		{"abc", false}, {"1.5", false}, {"-0.5", false}, {"2147483648", false}, {"-2147483648", false},
	} {
		if got := relayUpstreamHeader(config, "X-GpuStack-Request-Priority", c.value); got != c.want {
			t.Errorf("relay priority %q = %v, want %v", c.value, got, c.want)
		}
	}
	// A declared header is not subject to that rule.
	m, err := buildHeaderMatcher([]gjson.Result{gjson.Parse(`{"exact":"x-declared"}`)})
	if err != nil {
		t.Fatalf("buildHeaderMatcher: %v", err)
	}
	config.Authz.AllowedUpstreamHeaders = m
	if !relayUpstreamHeader(config, "x-declared", "anything") {
		t.Error("a declared header was not relayed")
	}
}
