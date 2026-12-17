// GPUStack-local tests (no upstream counterpart) for engine.go and for the
// two fields as FromJson reads them.

package provider

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestNormalizeEngine(t *testing.T) {
	cases := []struct {
		raw     string
		want    Engine
		warning bool
	}{
		{"", EngineNone, false},
		{"vllm", EngineVllm, false},
		{" SGLang ", EngineSglang, false},
		{"VLLM", EngineVllm, false},
		{"torch", EngineNone, true},
	}
	for _, c := range cases {
		got, warning := normalizeEngine(c.raw)
		if got != c.want || (warning != "") != c.warning {
			t.Errorf("%q: normalize = (%q, %q), want (%q, warning=%v)", c.raw, got, warning, c.want, c.warning)
		}
	}
}

// The fields are read by FromJson like any other, with their warnings
// exposed for the caller to log -- the same way upstreamProtocols' is.
func TestEngineAndRequestPriorityThroughFromJson(t *testing.T) {
	parse := func(raw string) *ProviderConfig {
		c := &ProviderConfig{}
		c.FromJson(gjson.Parse(raw))
		return c
	}

	c := parse(`{"engine":"sglang"}`)
	if c.engine != EngineSglang || c.GetEngineWarning() != "" {
		t.Errorf("engine = (%q, %q), want (sglang, no warning)", c.engine, c.GetEngineWarning())
	}
	if c.requestPriority != RequestPriorityAuto || c.GetRequestPriorityWarning() != "" {
		t.Errorf("absent requestPriority = (%q, %q), want (auto, no warning)", c.requestPriority, c.GetRequestPriorityWarning())
	}
	if got := c.GetRequestPriorityDirection(); got != PriorityLargeValueFirst {
		t.Errorf("sglang under auto = %d, want lvf", got)
	}

	c = parse(`{"engine":"vllm","requestPriority":"svf"}`)
	if c.engine != EngineVllm || c.requestPriority != RequestPrioritySVF || c.GetRequestPriorityWarning() != "" {
		t.Errorf("explicit = (%q, %q, %q)", c.engine, c.requestPriority, c.GetRequestPriorityWarning())
	}

	// An unknown engine behaves as unset and says so; under auto that is no
	// priority, an explicit direction still applies.
	c = parse(`{"engine":"torch"}`)
	if c.engine != EngineNone || !strings.Contains(c.GetEngineWarning(), "torch") {
		t.Errorf("unknown engine = (%q, %q)", c.engine, c.GetEngineWarning())
	}
	if got := c.GetRequestPriorityDirection(); got != PriorityNone {
		t.Errorf("unknown engine under auto = %d, want none", got)
	}
	c = parse(`{"engine":"torch","requestPriority":"lvf"}`)
	if got := c.GetRequestPriorityDirection(); got != PriorityLargeValueFirst {
		t.Errorf("unknown engine with lvf = %d, want lvf", got)
	}

	// An unknown requestPriority is off, never auto, and says so.
	c = parse(`{"engine":"sglang","requestPriority":"bogus"}`)
	if c.requestPriority != RequestPriorityOff || !strings.Contains(c.GetRequestPriorityWarning(), "bogus") {
		t.Errorf("unknown requestPriority = (%q, %q)", c.requestPriority, c.GetRequestPriorityWarning())
	}
	if got := c.GetRequestPriorityDirection(); got != PriorityNone {
		t.Errorf("unknown requestPriority under engine sglang = %d, want none (fail closed)", got)
	}

	// The removed key is reported, not read, and joins the other warning
	// rather than replacing it.
	c = parse(`{"requestPriorityTarget":"sglang"}`)
	if !strings.Contains(c.GetRequestPriorityWarning(), "requestPriorityTarget") {
		t.Errorf("legacy key not reported: %q", c.GetRequestPriorityWarning())
	}
	if got := c.GetRequestPriorityDirection(); got != PriorityNone {
		t.Errorf("legacy key was applied: direction = %d", got)
	}
	c = parse(`{"requestPriorityTarget":"sglang","requestPriority":"bogus"}`)
	w := c.GetRequestPriorityWarning()
	if !strings.Contains(w, "bogus") || !strings.Contains(w, "requestPriorityTarget") || !strings.Contains(w, "; ") {
		t.Errorf("warnings not joined: %q", w)
	}
}
