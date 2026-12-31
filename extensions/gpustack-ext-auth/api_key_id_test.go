// GPUStack-local tests (no upstream counterpart): the key id header that
// lets a usage report name the key row it belongs to
// (gpustack/gpustack#7584).

package main

import (
	"testing"
	"time"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
	"github.com/tidwall/gjson"
)

// apiKeyIDConfigJSON has a key and a ref carrying an id, one of each
// without, and the unreadable spellings.
const apiKeyIDConfigJSON = `{
  "local_auth": {
    "enabled": true,
    "keys": {
      "with":    {"digest": "sha256$aa$bb", "user_id": 7, "id": 58},
      "without": {"digest": "sha256$cc$dd", "user_id": 9},
      "null":    {"digest": "sha256$ee$ff", "user_id": 10, "id": null},
      "junk":    {"digest": "sha256$11$22", "user_id": 11, "id": "58"},
      "frac":    {"digest": "sha256$66$77", "user_id": 15, "id": 58.5},
      "zero":    {"digest": "sha256$88$99", "user_id": 16, "id": 0},
      "negative": {"digest": "sha256$99$aa", "user_id": 17, "id": -58},
      "expired": {"digest": "sha256$77$88", "user_id": 14, "id": 60, "exp": 1000}
    },
    "refs": {
      "61": {"id": 61},
      "77": {},
      "88": {"id": null}
    }
  },
  "route_match_regexes": ["^ns/ai-route-route-"]
}`

func apiKeyIDConfig(t *testing.T) PluginConfig {
	t.Helper()
	var config PluginConfig
	if err := parseGlobalConfig(gjson.Parse(apiKeyIDConfigJSON), &config); err != nil {
		t.Fatalf("parseGlobalConfig: %v", err)
	}
	return config
}

// The published value is copied when it is a plain positive integer, from
// either table; everything else -- absent, null, a string, a fraction, zero,
// negative -- is "no id", never an error.
func TestParseAPIKeyIDEntry(t *testing.T) {
	config := apiKeyIDConfig(t)

	cases := []struct {
		accessKey string
		want      *int64
	}{
		{"with", int64p(58)},
		{"without", nil},
		{"null", nil},
		{"junk", nil},
		{"frac", nil},
		{"zero", nil},
		{"negative", nil},
	}
	for _, c := range cases {
		got := config.LocalAuth.Keys[c.accessKey].ID
		switch {
		case c.want == nil && got != nil:
			t.Errorf("keys[%s].id = %d, want unset", c.accessKey, *got)
		case c.want != nil && got == nil:
			t.Errorf("keys[%s].id unset, want %d", c.accessKey, *c.want)
		case c.want != nil && *got != *c.want:
			t.Errorf("keys[%s].id = %d, want %d", c.accessKey, *got, *c.want)
		}
	}

	refs := config.LocalAuth.Refs
	if v := refs["61"].ID; v == nil || *v != 61 {
		t.Errorf("refs[61].id = %v, want 61", v)
	}
	if v := refs["77"].ID; v != nil {
		t.Errorf("refs[77].id = %d, want unset", *v)
	}
	if v := refs["88"].ID; v != nil {
		t.Errorf("refs[88].id = %d, want unset", *v)
	}
}

// The one spelling of a relayed id: a plain positive integer.
func TestParseAPIKeyID(t *testing.T) {
	for raw, want := range map[string]bool{
		"1": true, "58": true, "9223372036854775807": true,
		"": false, "0": false, "-1": false, "abc": false, "1.5": false,
		"1e3": false, "0x1": false, "+1": false, "9223372036854775808": false,
	} {
		if _, ok := parseAPIKeyID(raw); ok != want {
			t.Errorf("parseAPIKeyID(%q) ok = %v, want %v", raw, ok, want)
		}
	}
	// Surrounding whitespace is tolerated, as for the priority.
	if id, ok := parseAPIKeyID(" 58 "); !ok || id != 58 {
		t.Errorf("parseAPIKeyID(%q) = (%d, %v), want (58, true)", " 58 ", id, ok)
	}
}

// The lookup answers for both identity forms, and only for a live key whose
// entry carries an id.
func TestLocalAuthAPIKeyID(t *testing.T) {
	config := apiKeyIDConfig(t)
	now := time.Unix(2000, 0)

	cases := []struct {
		name string
		id   identity
		want int64
		ok   bool
	}{
		{"key with id", identity{State: identityResolved, AccessKey: "with"}, 58, true},
		{"ref with id", identity{State: identityResolved, Ref: "61"}, 61, true},
		{"key without id", identity{State: identityResolved, AccessKey: "without"}, 0, false},
		{"key with null id", identity{State: identityResolved, AccessKey: "null"}, 0, false},
		{"key with unreadable id", identity{State: identityResolved, AccessKey: "junk"}, 0, false},
		{"ref without id", identity{State: identityResolved, Ref: "77"}, 0, false},
		{"unknown key", identity{State: identityResolved, AccessKey: "nope"}, 0, false},
		{"unknown ref", identity{State: identityResolved, Ref: "nope"}, 0, false},
		{"anonymous", identity{State: identityResolved, Anonymous: true}, 0, false},
		{"unresolved", identity{State: identityUnresolved}, 0, false},
		{"expired key", identity{State: identityResolved, AccessKey: "expired"}, 0, false},
	}
	for _, c := range cases {
		got, ok := config.LocalAuth.apiKeyID(c.id, now)
		if ok != c.ok || got != c.want {
			t.Errorf("%s: apiKeyID = (%d, %v), want (%d, %v)", c.name, got, ok, c.want, c.ok)
		}
	}

	// An expired entry's id is honoured one second before expiry and not at
	// it -- the id is a property of a live key, like its priority.
	id := identity{State: identityResolved, AccessKey: "expired"}
	if _, ok := config.LocalAuth.apiKeyID(id, time.Unix(999, 0)); !ok {
		t.Error("a key one second before expiry lost its id")
	}
	if _, ok := config.LocalAuth.apiKeyID(id, time.Unix(1000, 0)); ok {
		t.Error("a key at its expiry kept its id")
	}
}

// The server's key id travels to the upstream request without being
// declared, like the marker and the priority.
func TestRelayResponseHeaderCarriesTheServerAPIKeyID(t *testing.T) {
	config := testConfig(t)
	config.Authz.AllowedUpstreamHeaders = nil

	if !relayResponseHeader(config, "X-GpuStack-Api-Key-Id") {
		t.Error("the server's key id header was not relayed")
	}
	// Nothing else is let through by the unconditional rule.
	if relayResponseHeader(config, "x-something-else") {
		t.Error("an unrelated response header was relayed")
	}

	// The value is held to the table's contract: it travels undeclared, so a
	// malformed one is dropped here instead of reaching token-usage.
	for _, c := range []struct {
		value string
		want  bool
	}{
		{"58", true}, {"1", true}, {"9223372036854775807", true},
		{"", false}, {"0", false}, {"-58", false}, {"abc", false}, {"58.0", false}, {"1e3", false},
	} {
		if got := relayUpstreamHeader(config, "X-GpuStack-Api-Key-Id", c.value); got != c.want {
			t.Errorf("relay key id %q = %v, want %v", c.value, got, c.want)
		}
	}
	// A declared header is not subject to that rule.
	config.Authz.AllowedUpstreamHeaders = mustHeaderMatcher(t, `[{"exact":"x-declared"}]`)
	if !relayUpstreamHeader(config, "x-declared", "anything") {
		t.Error("a declared header was not relayed")
	}
}

// A client must not be able to hand the authorization call a key id of its
// own choosing, whatever the allowed_headers matcher admits.
func TestBuildAuthzRequestHeadersDropsClientSuppliedAPIKeyID(t *testing.T) {
	config := testConfig(t)
	config.Authz.AllowedHeaders = mustHeaderMatcher(t, `[{"prefix":"x-"}]`)

	got := buildAuthzRequestHeaders(config, testRequestInfo, [][2]string{
		{headerAPIKeyID, "1"},
		{"x-higress-llm-model", "my-org/qwen3-8b"},
	}, identity{State: identityUnresolved}, testConn)

	if v := got.Get(headerAPIKeyID); v != "" {
		t.Fatalf("a client-supplied key id reached the authorization call: %q", v)
	}
}

// apiKeyIDCRJSON is a CR whose one key carries an id and is unrestricted, so
// an authed route skips the authorization call and the plugin has to stamp
// the id itself.
const apiKeyIDCRJSON = `{
  "route_match_regexes": ["^ns/ai-route-route-"],
  "local_auth": {
    "enabled": true,
    "keys": {
      "3192253c1f4a9b7e": {"digest": "` + vectorDigest + `", "user_id": 7, "unrestricted": true, "id": 58}
    },
    "refs": {}
  },
  "authz": {
    "endpoint": {"service_name": "gpustack", "service_port": 80, "path": "/token-auth"},
    "authorization_request": {"allowed_headers": [{"exact": "x-api-key"}, {"exact": "authorization"}]}
  },
  "upstream_request": {"headers_to_remove": []},
  "_rules_": [
    {
      "_match_route_prefix_": ["ns/ai-route-route-"],
      "authed_routes": ["42"]
    }
  ]
}`

func newAPIKeyIDHost(t *testing.T) wasmtest.TestHost {
	t.Helper()
	host, status := wasmtest.NewTestHost([]byte(apiKeyIDCRJSON))
	if status != types.OnPluginStartStatusOK {
		t.Fatalf("plugin start: %v", status)
	}
	t.Cleanup(host.Reset)
	host.InitHttp()
	if err := host.SetRouteName("ns/ai-route-route-42.internal"); err != nil {
		t.Fatal(err)
	}
	return host
}

func requestHeaderValue(headers [][2]string, name string) (string, bool) {
	return wasmtest.GetHeaderValue(headers, name)
}

// A client-supplied copy is dropped on entry and never reaches the upstream
// request, whatever the plugin does afterwards.
func TestClientAPIKeyIDIsDroppedOnEntry(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newAPIKeyIDHost(t)
		action := host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/v1/chat/completions"},
			{"authorization", "Bearer gpustack_ffffffffffffffff_" + vectorSecret},
			{"x-higress-llm-model", "my-org/qwen3-8b"},
			{headerAPIKeyID, "1"},
		})
		if action != types.HeaderStopAllIterationAndWatermark {
			t.Fatalf("request headers action = %v; want the authorization wait", action)
		}
		if calls := host.GetHttpCalloutAttributes(); len(calls) != 1 {
			t.Fatalf("authorization callouts = %d, want 1", len(calls))
		}
		host.CallOnHttpCall([][2]string{{":status", "200"}}, nil)

		if v, ok := requestHeaderValue(host.GetRequestHeaders(), headerAPIKeyID); ok {
			t.Errorf("the client's key id survived to the upstream request: %q", v)
		}
	})
}

// On the local-skip path the plugin stamps the id from the entry that
// answered for the caller -- here a `keys` entry, resolved from the
// credential.
func TestLocalSkipStampsAPIKeyIDFromKeys(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newAPIKeyIDHost(t)
		action := host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/v1/chat/completions"},
			{"authorization", "Bearer gpustack_3192253c1f4a9b7e_" + vectorSecret},
			{"x-higress-llm-model", "my-org/qwen3-8b"},
		})
		if action != types.ActionContinue {
			t.Fatalf("request headers action = %v; want a local allow", action)
		}
		if calls := host.GetHttpCalloutAttributes(); len(calls) != 0 {
			t.Fatalf("authorization callouts = %d, want 0", len(calls))
		}
		v, ok := requestHeaderValue(host.GetRequestHeaders(), headerAPIKeyID)
		if !ok || v != "58" {
			t.Errorf("key id = (%q, %v), want 58 from the keys entry", v, ok)
		}
	})
}

// The same from a `refs` entry: a custom key the plugin cannot verify is
// named by a marker on the fallback pass, and the id is still published.
func TestLocalSkipStampsAPIKeyIDFromRefs(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host, status := wasmtest.NewTestHost([]byte(`{
			"route_match_regexes": ["^ns/ai-route-route-"],
			"local_auth": {"enabled": true, "refs": {"58": {"unrestricted": true, "id": 58}}},
			"auth_cache": {"header": "x-gpustack-auth-cache", "signing_key": "` + vectorMarkerKey + `"},
			"authz": {"endpoint": {"service_name": "gpustack", "service_port": 80, "path": "/token-auth"}},
			"_rules_": [{"_match_route_prefix_": ["ns/ai-route-route-"], "authed_routes": ["42"]}]
		}`))
		if status != types.OnPluginStartStatusOK {
			t.Fatalf("plugin start: %v", status)
		}
		t.Cleanup(host.Reset)
		host.InitHttp()
		if err := host.SetRouteName("ns/ai-route-route-42.internal"); err != nil {
			t.Fatal(err)
		}
		// The vector marker names `ak:3192253c1f4a9b7e`, which is not in refs;
		// mint one for `ref:58` on the connection the test host reports.
		conn := "10.42.0.1:19236"
		if err := host.SetProperty([]string{"source", "address"}, []byte(conn)); err != nil {
			t.Fatal(err)
		}
		claims := markerClaims{ID: "ref:58", Consumer: "custom.gpustack-9", Model: "my-org/qwen3-8b", Conn: conn}
		token, err := signMarker([]byte(vectorMarkerKey), claims, markerNow().Add(markerTTL))
		if err != nil {
			t.Fatalf("signMarker: %v", err)
		}

		action := host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/v1/chat/completions"},
			{"x-gpustack-auth-cache", token},
			{"x-higress-llm-model", "my-org/qwen3-8b"},
		})
		if action != types.ActionContinue {
			t.Fatalf("request headers action = %v; want a local allow", action)
		}
		v, ok := requestHeaderValue(host.GetRequestHeaders(), headerAPIKeyID)
		if !ok || v != "58" {
			t.Errorf("key id = (%q, %v), want 58 from the refs entry", v, ok)
		}
	})
}

// A legacy entry without `id` emits nothing: the header stays absent rather
// than carrying a guess, and the report falls back to the access key.
func TestLocalSkipEmitsNothingWithoutAnID(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host, status := wasmtest.NewTestHost([]byte(`{
			"route_match_regexes": ["^ns/ai-route-route-"],
			"local_auth": {
				"enabled": true,
				"keys": {"3192253c1f4a9b7e": {"digest": "` + vectorDigest + `", "user_id": 7, "unrestricted": true}}
			},
			"authz": {"endpoint": {"service_name": "gpustack", "service_port": 80, "path": "/token-auth"}},
			"_rules_": [{"_match_route_prefix_": ["ns/ai-route-route-"], "authed_routes": ["42"]}]
		}`))
		if status != types.OnPluginStartStatusOK {
			t.Fatalf("plugin start: %v", status)
		}
		t.Cleanup(host.Reset)
		host.InitHttp()
		if err := host.SetRouteName("ns/ai-route-route-42.internal"); err != nil {
			t.Fatal(err)
		}
		action := host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/v1/chat/completions"},
			{"authorization", "Bearer gpustack_3192253c1f4a9b7e_" + vectorSecret},
			{"x-higress-llm-model", "my-org/qwen3-8b"},
		})
		if action != types.ActionContinue {
			t.Fatalf("request headers action = %v; want a local allow", action)
		}
		if v, ok := requestHeaderValue(host.GetRequestHeaders(), headerAPIKeyID); ok {
			t.Errorf("an entry without id published a key id: %q", v)
		}
	})
}

// On the server-authorised path the server's own id is relayed from the 200
// and outranks the table: the server is the authority, and it also names the
// key when the plugin could not.
func TestServerAPIKeyIDIsRelayedAndOutranksTheTable(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host, status := wasmtest.NewTestHost([]byte(`{
			"route_match_regexes": ["^ns/ai-route-route-"],
			"local_auth": {
				"enabled": true,
				"keys": {"3192253c1f4a9b7e": {"digest": "` + vectorDigest + `", "user_id": 7, "unrestricted": true, "id": 58}}
			},
			"authz": {"endpoint": {"service_name": "gpustack", "service_port": 80, "path": "/token-auth"}},
			"_rules_": []
		}`))
		if status != types.OnPluginStartStatusOK {
			t.Fatalf("plugin start: %v", status)
		}
		t.Cleanup(host.Reset)
		host.InitHttp()
		if err := host.SetRouteName("ns/ai-route-route-42.internal"); err != nil {
			t.Fatal(err)
		}

		// The server says 99; the table says 58. The server wins.
		for _, tc := range []struct {
			serverID string
			want     string
		}{
			{"99", "99"},      // the server's value outranks the table's
			{"garbage", "58"}, // malformed is dropped, so the table's is used
			{"", "58"},        // absent: the table's is used
		} {
			action := host.CallOnHttpRequestHeaders([][2]string{
				{":authority", "gateway"},
				{":method", "POST"},
				{":path", "/v1/chat/completions"},
				{"authorization", "Bearer gpustack_3192253c1f4a9b7e_" + vectorSecret},
				{"x-higress-llm-model", "my-org/qwen3-8b"},
			})
			if action != types.HeaderStopAllIterationAndWatermark {
				t.Fatalf("request headers action = %v; want the authorization wait", action)
			}
			var resp [][2]string
			if tc.serverID != "" {
				resp = [][2]string{{":status", "200"}, {"x-mse-consumer", "3192253c1f4a9b7e.gpustack-7"}, {headerAPIKeyID, tc.serverID}}
			} else {
				resp = [][2]string{{":status", "200"}, {"x-mse-consumer", "3192253c1f4a9b7e.gpustack-7"}}
			}
			host.CallOnHttpCall(resp, nil)
			v, _ := requestHeaderValue(host.GetRequestHeaders(), headerAPIKeyID)
			if v != tc.want {
				t.Errorf("server id %q: key id = %q, want %q", tc.serverID, v, tc.want)
			}
		}
	})
}
