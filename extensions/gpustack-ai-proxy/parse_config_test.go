// This file is forked from the Higress ai-proxy plugin.
// Upstream: https://github.com/alibaba/higress/blob/36f2f1ac5c7305c5a46c296c617b45d1fbacb7d3/plugins/wasm-go/extensions/ai-proxy/parse_config_test.go
// Forked into gpustack/gpustack-higress-plugins at higress commit 36f2f1ac5c73.
// Local modifications may diverge from upstream; keep this attribution when editing.

package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-ai-proxy/config"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestParseGlobalAndOverrideConfig(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		bootstrap, st := wasmtest.NewTestHost(json.RawMessage(`{"provider":{"type":"generic","genericHost":"http://127.0.0.1:1","apiTokens":["bootstrap"]}}`))
		require.Equal(t, types.OnPluginStartStatusOK, st)
		defer bootstrap.Reset()

		t.Run("parse_global_empty_ok", func(t *testing.T) {
			var c config.PluginConfig
			err := ParseGlobalConfigForTest(gjson.Parse(`{}`), &c)
			require.NoError(t, err)
			require.Nil(t, c.GetProviderConfig())
		})

		t.Run("parse_global_invalid_provider", func(t *testing.T) {
			var c config.PluginConfig
			err := ParseGlobalConfigForTest(gjson.Parse(`{"provider":{"type":"not-a-real-provider","apiTokens":["x"]}}`), &c)
			require.Error(t, err)
		})

		// GPUStack-local (gpustack/gpustack#6847): the deny sentinel rides the
		// provider config next to modelMapping; absent keeps the deny off.
		t.Run("parse_model_deny_sentinel", func(t *testing.T) {
			var c config.PluginConfig
			err := ParseGlobalConfigForTest(gjson.Parse(`{"provider":{"type":"openai","apiTokens":["x"],"modelMapping":{"gpt-4o":"gpt-4o","*":"not-found-model"},"modelDenySentinel":"not-found-model"}}`), &c)
			require.NoError(t, err)
			require.Equal(t, "not-found-model", c.GetProviderConfig().GetModelDenySentinel())

			var unset config.PluginConfig
			err = ParseGlobalConfigForTest(gjson.Parse(`{"provider":{"type":"openai","apiTokens":["x"]}}`), &unset)
			require.NoError(t, err)
			require.Equal(t, "", unset.GetProviderConfig().GetModelDenySentinel())
		})

		t.Run("parse_override_switches_active_provider", func(t *testing.T) {
			globalJSON := `{"providers":[
				{"id":"p1","type":"generic","genericHost":"http://127.0.0.1:8080","apiTokens":["t"]},
				{"id":"p2","type":"generic","genericHost":"http://127.0.0.1:8081","apiTokens":["u"]}
			],"activeProviderId":"p1"}`

			var global config.PluginConfig
			require.NoError(t, ParseGlobalConfigForTest(gjson.Parse(globalJSON), &global))
			require.Equal(t, "p1", global.GetProviderConfig().GetId())

			var rule config.PluginConfig
			err := ParseOverrideRuleConfigForTest(gjson.Parse(`{"activeProviderId":"p2"}`), global, &rule)
			require.NoError(t, err)
			require.Equal(t, "p2", rule.GetProviderConfig().GetId())
		})

		t.Run("parse_override_invalid_fails", func(t *testing.T) {
			var global config.PluginConfig
			require.NoError(t, ParseGlobalConfigForTest(gjson.Parse(`{"provider":{"type":"generic","genericHost":"http://127.0.0.1:1","apiTokens":["a"]}}`), &global))

			var rule config.PluginConfig
			err := ParseOverrideRuleConfigForTest(gjson.Parse(`{"provider":{"type":"azure","apiTokens":["t"]}}`), global, &rule)
			require.Error(t, err)
			require.Contains(t, strings.ToLower(err.Error()), "azure")
		})
	})
}
