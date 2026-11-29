package main

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// The worker parses the service segment verbatim, so the derivation is
// pinned to the predecessor's exact behaviour -- including that a subset
// cluster is reduced the same way (unlike serviceKey / clusterFQDN).
func TestClusterServiceName(t *testing.T) {
	tests := []struct {
		cluster string
		want    string
		wantErr bool
	}{
		{"outbound|80||model-2-12.static", "model-2-12.static", false},
		{"outbound|80||provider-5.static", "provider-5.static", false},
		{"outbound|80|v1|model-2-12.static", "model-2-12.static", false},
		{"inbound|80||model-2-12.static", "model-2-12.static", false},
		// The predecessor's error case: fewer than four segments.
		{"model-2-12.static", "", true},
		{"", "", true},
		// Four segments but an empty service: not a target, so not written.
		{"outbound|80||", "", true},
	}
	for _, tt := range tests {
		got, err := clusterServiceName(tt.cluster)
		if (err != nil) != tt.wantErr {
			t.Errorf("clusterServiceName(%q) err = %v, wantErr %v", tt.cluster, err, tt.wantErr)
		}
		if got != tt.want {
			t.Errorf("clusterServiceName(%q) = %q, want %q", tt.cluster, got, tt.want)
		}
	}
}

func TestParseConfigRouteTargetHeaders(t *testing.T) {
	tests := []struct {
		name   string
		json   string
		wantOn bool
	}{
		// The finisher's existing CRs: no header names, feature off.
		{"absent: off", `{"mode":"finisher"}`, false},
		{"configured: on, no path settings needed", `{"mode":"finisher","clusterNameHeader":" X-GPUStack-Model-Instance ","routeNameHeader":"X-GPUStack-Route-Name"}`, true},
		{"route name only", `{"routeNameHeader":"X-GPUStack-Route-Name"}`, true},
		{"the body-rewrite list has no bearing on the feature", `{"mode":"finisher","enableOnPathSuffix":["/v1/chat/completions"]}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var c Config
			if err := parseConfig(gjson.Parse(tt.json), &c); err != nil {
				t.Fatalf("parseConfig: %v", err)
			}
			if c.routeTargetHeadersOn() != tt.wantOn {
				t.Errorf("routeTargetHeadersOn() = %v, want %v", c.routeTargetHeadersOn(), tt.wantOn)
			}
			// Names are trimmed: a stray space in a header name is a header
			// Envoy will not match against anything.
			if want := strings.TrimSpace(gjson.Parse(tt.json).Get("clusterNameHeader").String()); c.clusterNameHeader != want {
				t.Errorf("clusterNameHeader = %q, want %q", c.clusterNameHeader, want)
			}
		})
	}

	// enableOnPathSuffix keeps serving the body rewrite whatever the
	// route-target settings say.
	c := parse(t, `{"mode":"finisher","clusterNameHeader":"x"}`)
	if strings.Join(c.enableOnPathSuffix, ",") != strings.Join(defaultPathSuffixes(), ",") {
		t.Errorf("enableOnPathSuffix = %q, want the body-rewrite defaults", c.enableOnPathSuffix)
	}
}

func TestOverrideInheritsRouteTargetHeaders(t *testing.T) {
	global := parse(t, `{"mode":"finisher","clusterNameHeader":"X-GPUStack-Model-Instance","routeNameHeader":"X-GPUStack-Route-Name"}`)
	tests := []struct {
		name        string
		rule        string
		wantOn      bool
		wantRoute   string
		wantCluster string
	}{
		{"rule silent: inherits", `{}`, true, "X-GPUStack-Route-Name", "X-GPUStack-Model-Instance"},
		{"rule overrides the route name", `{"routeNameHeader":"X-Other"}`, true, "X-Other", "X-GPUStack-Model-Instance"},
		// An empty name on the rule exists, so it is not inherited: off.
		{"rule turns the feature off", `{"clusterNameHeader":"","routeNameHeader":""}`, false, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var c Config
			if err := parseOverrideConfig(gjson.Parse(tt.rule), global, &c); err != nil {
				t.Fatalf("parseOverrideConfig: %v", err)
			}
			if c.routeTargetHeadersOn() != tt.wantOn || c.routeNameHeader != tt.wantRoute || c.clusterNameHeader != tt.wantCluster {
				t.Errorf("got (on=%v, route=%q, cluster=%q), want (%v, %q, %q)",
					c.routeTargetHeadersOn(), c.routeNameHeader, c.clusterNameHeader, tt.wantOn, tt.wantRoute, tt.wantCluster)
			}
		})
	}

	// A zero-valued global (its parse failed) leaves the rule's own parse.
	var d Config
	if err := parseOverrideConfig(gjson.Parse(`{}`), Config{}, &d); err != nil {
		t.Fatal(err)
	}
	if d.routeTargetHeadersOn() {
		t.Error("zero global: route-target headers on, want off")
	}
}
