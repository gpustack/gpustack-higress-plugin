// GPUStack-local tests: verified API-key identity propagation from local_auth
// and /token-auth responses to gpustack-token-usage (gpustack/gpustack#7584).

package main

import (
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

const apiKeyIdentityConfigJSON = `{
  "local_auth": {
    "enabled": true,
    "keys": {
      "orgkey": {
        "digest": "sha256$aa$bb",
        "user_id": 7,
        "key_id": 42,
        "name": "org-key / 测试",
        "owner_principal_id": 100
      },
      "customkey": {
        "digest": "sha256$cc$dd",
        "user_id": 8,
        "key_id": 43,
        "name": "custom-key",
        "is_custom": true,
        "owner_principal_id": 200
      },
      "adminall": {
        "digest": "sha256$ee$ff",
        "user_id": 1,
        "key_id": 44,
        "name": "admin-all"
      },
      "legacy": {
        "digest": "sha256$11$22",
        "user_id": 9
      },
      "expired": {
        "digest": "sha256$33$44",
        "user_id": 10,
        "key_id": 45,
        "name": "expired-key",
        "owner_principal_id": 300,
        "exp": 1000
      },
      "malformed": {
        "digest": "sha256$55$66",
        "user_id": 11,
        "key_id": 0,
        "name": 123,
        "owner_principal_id": -5
      }
    },
    "refs": {
      "58": {
        "name": "ref-custom",
        "is_custom": true,
        "owner_principal_id": 250
      },
      "77": {
        "unrestricted": true
      }
    }
  },
  "route_match_regexes": ["^ns/ai-route-route-"]
}`

func apiKeyIdentityConfig(t *testing.T) PluginConfig {
	t.Helper()
	var config PluginConfig
	if err := parseGlobalConfig(gjson.Parse(apiKeyIdentityConfigJSON), &config); err != nil {
		t.Fatalf("parseGlobalConfig: %v", err)
	}
	return config
}

func headerMap(headers [][2]string) map[string]string {
	m := make(map[string]string, len(headers))
	for _, h := range headers {
		m[h[0]] = h[1]
	}
	return m
}

func TestAPIKeyIdentityHeadersFromLocalAuth(t *testing.T) {
	config := apiKeyIdentityConfig(t)
	now := markerNow()

	t.Run("org generated key with unicode name", func(t *testing.T) {
		got := headerMap(apiKeyIdentityHeaders(config, identity{
			State: identityResolved, Source: sourceKeys, AccessKey: "orgkey",
		}, now))
		if got[headerApiKeyID] != "42" {
			t.Errorf("api-key-id = %q, want 42", got[headerApiKeyID])
		}
		if got[headerApiKeyName] != "org-key%20%2F%20%E6%B5%8B%E8%AF%95" {
			t.Errorf("api-key-name = %q, want percent-encoded UTF-8", got[headerApiKeyName])
		}
		if got[headerApiKeyIsCustom] != "false" {
			t.Errorf("api-key-is-custom = %q, want false", got[headerApiKeyIsCustom])
		}
		if got[headerConsumerPrincipalID] != "100" {
			t.Errorf("consumer-principal-id = %q, want 100", got[headerConsumerPrincipalID])
		}
	})

	t.Run("custom key", func(t *testing.T) {
		got := headerMap(apiKeyIdentityHeaders(config, identity{
			State: identityResolved, Source: sourceKeys, AccessKey: "customkey",
		}, now))
		if got[headerApiKeyID] != "43" || got[headerApiKeyIsCustom] != "true" || got[headerConsumerPrincipalID] != "200" {
			t.Errorf("unexpected custom key headers: %v", got)
		}
	})

	t.Run("admin all-scope key omits consumer principal id", func(t *testing.T) {
		got := headerMap(apiKeyIdentityHeaders(config, identity{
			State: identityResolved, Source: sourceKeys, AccessKey: "adminall",
		}, now))
		if got[headerApiKeyID] != "44" || got[headerApiKeyName] != "admin-all" || got[headerApiKeyIsCustom] != "false" {
			t.Errorf("unexpected admin key headers: %v", got)
		}
		if _, ok := got[headerConsumerPrincipalID]; ok {
			t.Errorf("consumer-principal-id should be omitted for null-owner key: %v", got)
		}
	})

	t.Run("ref entry derives key_id from ref key", func(t *testing.T) {
		got := headerMap(apiKeyIdentityHeaders(config, identity{
			State: identityResolved, Source: sourceCache, Ref: "58",
		}, now))
		if got[headerApiKeyID] != "58" || got[headerApiKeyName] != "ref-custom" ||
			got[headerApiKeyIsCustom] != "true" || got[headerConsumerPrincipalID] != "250" {
			t.Errorf("unexpected ref headers: %v", got)
		}
	})

	t.Run("legacy CR entries without identity metadata emit nothing", func(t *testing.T) {
		for _, id := range []identity{
			{State: identityResolved, Source: sourceKeys, AccessKey: "legacy"},
			{State: identityResolved, Source: sourceCache, Ref: "77"},
			{State: identityResolved, Source: sourceKeys, AccessKey: "malformed"},
			{State: identityResolved, Source: sourceKeys, AccessKey: "expired"},
			{State: identityResolved, Source: sourceAnonymous, Anonymous: true},
			{State: identityUnresolved},
		} {
			if got := apiKeyIdentityHeaders(config, id, now); len(got) != 0 {
				t.Errorf("identity %+v emitted headers %v, want none", id, got)
			}
		}
	})

	t.Run("expired key honoured before expiry only", func(t *testing.T) {
		id := identity{State: identityResolved, Source: sourceKeys, AccessKey: "expired"}
		if got := apiKeyIdentityHeaders(config, id, time.Unix(999, 0)); len(got) == 0 {
			t.Error("expected headers 1s before expiry")
		}
		if got := apiKeyIdentityHeaders(config, id, time.Unix(1000, 0)); len(got) != 0 {
			t.Errorf("expected no headers at expiry, got %v", got)
		}
	})

	t.Run("disabled local_auth emits nothing", func(t *testing.T) {
		off := apiKeyIdentityConfig(t)
		off.LocalAuth.Enabled = false
		if got := apiKeyIdentityHeaders(off, identity{
			State: identityResolved, Source: sourceKeys, AccessKey: "orgkey",
		}, now); len(got) != 0 {
			t.Errorf("expected no headers when local_auth disabled, got %v", got)
		}
	})
}

func TestRelayAPIKeyIdentityHeadersValidation(t *testing.T) {
	config := apiKeyIdentityConfig(t)
	cases := []struct {
		name  string
		value string
		want  bool
	}{
		{headerApiKeyID, "42", true},
		{headerApiKeyID, "0", false},
		{headerApiKeyID, "-1", false},
		{headerApiKeyID, "abc", false},
		{headerConsumerPrincipalID, "100", true},
		{headerConsumerPrincipalID, "0", false},
		{headerConsumerPrincipalID, "1.5", false},
		{headerApiKeyIsCustom, "true", true},
		{headerApiKeyIsCustom, "false", true},
		{headerApiKeyIsCustom, "yes", false},
		{headerApiKeyName, "org-key", true},
		{headerApiKeyName, "   ", false},
	}
	for _, c := range cases {
		if got := relayUpstreamHeader(config, c.name, c.value); got != c.want {
			t.Errorf("relayUpstreamHeader(%q, %q) = %v, want %v", c.name, c.value, got, c.want)
		}
	}
}

func TestBuildAuthzRequestHeadersStripsSpoofedAPIKeyIdentity(t *testing.T) {
	config := apiKeyIdentityConfig(t)
	m, err := buildHeaderMatcher(gjson.Parse(`[{"prefix": "x-gpustack-"}]`).Array())
	if err != nil {
		t.Fatalf("buildHeaderMatcher: %v", err)
	}
	config.Authz.AllowedHeaders = m
	reqHeaders := [][2]string{
		{"authorization", "Bearer gpustack_ak_sk"},
		{headerApiKeyID, "999"},
		{headerApiKeyName, "spoofed"},
		{headerApiKeyIsCustom, "true"},
		{headerConsumerPrincipalID, "888"},
	}
	out := buildAuthzRequestHeaders(
		config,
		requestInfo{Method: "POST", Path: "/v1/chat/completions", Host: "gw", Scheme: "http"},
		reqHeaders,
		identity{State: identityUnresolved},
		"127.0.0.1:1234",
	)
	for _, name := range apiKeyIdentityHeadersList {
		if v := out.Get(name); v != "" {
			t.Errorf("authz request retained spoofed %s=%q", name, v)
		}
	}
}
