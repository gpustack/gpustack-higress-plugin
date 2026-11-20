package main

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestConfigDefaults(t *testing.T) {
	var c Config
	if err := parseConfig(gjson.Parse(`{}`), &c); err != nil {
		t.Fatal(err)
	}
	if !c.shouldEnable() {
		t.Error("enabled should default to true")
	}
	if c.weight != defaultWeight {
		t.Errorf("weight = %v, want %v", c.weight, defaultWeight)
	}
	if c.blockSize != defaultBlockSize {
		t.Errorf("blockSize = %d, want %d", c.blockSize, defaultBlockSize)
	}
	if c.maxBlocksToMatch != defaultMaxBlocksToMatch {
		t.Errorf("maxBlocksToMatch = %d, want %d", c.maxBlocksToMatch, defaultMaxBlocksToMatch)
	}
	if !matchPathSuffix("/v1/chat/completions", c.enableOnPathSuffix) {
		t.Error("the default gate must cover /chat/completions")
	}
	if matchPathSuffix("/v1/files", c.enableOnPathSuffix) {
		t.Error("the default gate must not cover non-inference paths")
	}
}

func TestMatchPathSuffix(t *testing.T) {
	suffixes := []string{"/chat/completions", "/completions"}
	for path, want := range map[string]bool{
		"/v1/chat/completions": true,
		"/v1/completions":      true,
		"/v1/models":           false,
		"/v1/files":            false,
	} {
		if got := matchPathSuffix(path, suffixes); got != want {
			t.Errorf("matchPathSuffix(%q) = %v, want %v", path, got, want)
		}
	}
	if !matchPathSuffix("/anything", []string{"*"}) {
		t.Error("* must match every path")
	}
}

func TestConfigPathGateOverride(t *testing.T) {
	var c Config
	if err := parseConfig(gjson.Parse(`{"enableOnPathSuffix":["/custom"]}`), &c); err != nil {
		t.Fatal(err)
	}
	if len(c.enableOnPathSuffix) != 1 || c.enableOnPathSuffix[0] != "/custom" {
		t.Fatalf("enableOnPathSuffix = %v", c.enableOnPathSuffix)
	}
	if err := parseConfig(gjson.Parse(`{"enableOnPathSuffix":"/x"}`), &c); err == nil {
		t.Fatal("expected an error for a non-array enableOnPathSuffix")
	}
}

func TestConfigExplicitDisableIsInert(t *testing.T) {
	var c Config
	if err := parseConfig(gjson.Parse(`{"enabled":false}`), &c); err != nil {
		t.Fatal(err)
	}
	if c.shouldEnable() {
		t.Fatal("explicit false must disable the scorer")
	}
}

// gjson's Bool() would read "yes" as false, which is indistinguishable from a
// deliberate disable; a non-boolean is a config error instead.
func TestConfigRejectsNonBooleanEnabled(t *testing.T) {
	var c Config
	if err := parseConfig(gjson.Parse(`{"enabled":"yes"}`), &c); err == nil {
		t.Fatal("expected an error for a non-boolean enabled")
	}
}

func TestConfigRejectsNonPositiveBlockSize(t *testing.T) {
	var c Config
	if err := parseConfig(gjson.Parse(`{"blockSize":0}`), &c); err == nil {
		t.Fatal("expected an error for blockSize 0")
	}
}

func TestOverrideInheritsEnabledAndWeight(t *testing.T) {
	var global Config
	if err := parseConfig(gjson.Parse(`{"enabled":true,"weight":3}`), &global); err != nil {
		t.Fatal(err)
	}

	var rule Config
	if err := parseOverrideConfig(gjson.Parse(`{"blockSize":32}`), global, &rule); err != nil {
		t.Fatal(err)
	}
	if !rule.shouldEnable() {
		t.Error("enabled was not inherited")
	}
	if rule.weight != 3 {
		t.Errorf("weight = %v, want inherited 3", rule.weight)
	}
	if rule.blockSize != 32 {
		t.Errorf("blockSize = %d, want the rule's own 32", rule.blockSize)
	}
}

func TestOverrideRespectsExplicitRuleValue(t *testing.T) {
	var global Config
	if err := parseConfig(gjson.Parse(`{"enabled":true,"weight":3}`), &global); err != nil {
		t.Fatal(err)
	}

	var rule Config
	if err := parseOverrideConfig(gjson.Parse(`{"enabled":false,"weight":0.5}`), global, &rule); err != nil {
		t.Fatal(err)
	}
	if rule.shouldEnable() {
		t.Error("the rule's explicit false must win")
	}
	if rule.weight != 0.5 {
		t.Errorf("weight = %v, want the rule's own 0.5", rule.weight)
	}
}
