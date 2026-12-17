// GPUStack-local tests (no upstream counterpart) for upstream_protocols.go.

package provider

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/tidwall/gjson"
)

func TestParseUpstreamProtocols(t *testing.T) {
	cases := []struct {
		name    string
		json    string
		openai  bool
		anthro  bool
		warning bool
	}{
		{"absent", `{}`, true, true, false},
		{"null", `{"upstreamProtocols":null}`, true, true, false},
		{"empty list", `{"upstreamProtocols":[]}`, true, true, false},
		{"not a list", `{"upstreamProtocols":"openai"}`, true, true, false},
		{"openai only", `{"upstreamProtocols":["openai"]}`, true, false, false},
		{"anthropic only", `{"upstreamProtocols":["anthropic"]}`, false, true, false},
		{"both", `{"upstreamProtocols":["openai","anthropic"]}`, true, true, false},
		{"spelling", `{"upstreamProtocols":[" OpenAI ","ANTHROPIC"]}`, true, true, false},
		{"duplicates", `{"upstreamProtocols":["openai","openai"]}`, true, false, false},
		{"unknown dropped", `{"upstreamProtocols":["openai","gemini"]}`, true, false, true},
		{"all unknown is both, loudly", `{"upstreamProtocols":["gpt","claude"]}`, true, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, warning := parseUpstreamProtocols(gjson.Parse(c.json).Get("upstreamProtocols"))
			assert.Equal(t, c.openai, p.OpenAI(), "openai")
			assert.Equal(t, c.anthro, p.Anthropic(), "anthropic")
			assert.Equal(t, c.anthro && !c.openai, p.AnthropicOnly(), "anthropic only")
			assert.Equal(t, c.warning, warning != "", "warning: %q", warning)
		})
	}
}

// The warning names what was dropped and, when nothing valid was left, says
// what the provider is now assumed to serve.
func TestParseUpstreamProtocolsWarningText(t *testing.T) {
	_, warning := parseUpstreamProtocols(gjson.Parse(`["openai","gemini"]`))
	assert.Contains(t, warning, "gemini")
	assert.NotContains(t, warning, "treating the provider")

	_, warning = parseUpstreamProtocols(gjson.Parse(`["gpt","claude","zzz"]`))
	assert.Contains(t, warning, "claude, gpt, zzz") // sorted, so the log is comparable
	assert.Contains(t, warning, "treating the provider as serving both")
}

// The field is read by FromJson like any other, with its warning exposed the
// same way requestPriorityTarget's is.
func TestUpstreamProtocolsThroughFromJson(t *testing.T) {
	c := &ProviderConfig{}
	c.FromJson(gjson.Parse(`{"id":"p","type":"gpustack-model","upstreamProtocols":["anthropic","nope"]}`))
	assert.True(t, c.GetUpstreamProtocols().AnthropicOnly())
	assert.Contains(t, c.GetUpstreamProtocolsWarning(), "nope")
}
