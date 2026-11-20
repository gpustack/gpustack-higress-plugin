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
	if c.client != nil {
		t.Error("no redis block must leave the client nil (inert scorer)")
	}
}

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

// A malformed redis value must not read as "no redis configured": the
// deployment would believe the scorer is active while it silently abstains.
func TestConfigRejectsMalformedRedis(t *testing.T) {
	for _, config := range []string{
		`{"redis":"yes"}`,
		`{"redis":[]}`,
		`{"redis":{}}`,
		`{"redis":{"service_name":"gpustack-redis.static","service_port":70000}}`,
	} {
		var c Config
		if err := parseConfig(gjson.Parse(config), &c); err == nil {
			t.Errorf("%s: expected an error", config)
		}
	}
}

func TestParseRedisSettingsDefaultsPortAndTimeout(t *testing.T) {
	s, err := parseRedisSettings(gjson.Parse(`{"service_name":"gpustack-redis.static"}`))
	if err != nil {
		t.Fatal(err)
	}
	if s.ServicePort != staticRedisPort {
		t.Errorf("service_port = %d, want %d for a .static registry", s.ServicePort, staticRedisPort)
	}
	if s.TimeoutMs != defaultRedisTimeoutMs {
		t.Errorf("timeout = %d, want %d", s.TimeoutMs, defaultRedisTimeoutMs)
	}
}

func TestParseRedisSettingsExplicit(t *testing.T) {
	s, err := parseRedisSettings(gjson.Parse(
		`{"service_name":"redis.example.com","service_port":6380,"database":3,"timeout":250}`))
	if err != nil {
		t.Fatal(err)
	}
	if s.ServicePort != 6380 || s.Database != 3 || s.TimeoutMs != 250 {
		t.Fatalf("settings = %+v", s)
	}
}

func TestOverrideInheritsScalars(t *testing.T) {
	var global Config
	if err := parseConfig(gjson.Parse(`{"enabled":true,"weight":2,"blockSize":32}`), &global); err != nil {
		t.Fatal(err)
	}

	var rule Config
	if err := parseOverrideConfig(gjson.Parse(`{}`), global, &rule); err != nil {
		t.Fatal(err)
	}
	if !rule.shouldEnable() {
		t.Error("enabled was not inherited")
	}
	if rule.weight != 2 {
		t.Errorf("weight = %v, want inherited 2", rule.weight)
	}
	if rule.blockSize != 32 {
		t.Errorf("blockSize = %d, want inherited 32", rule.blockSize)
	}
}
