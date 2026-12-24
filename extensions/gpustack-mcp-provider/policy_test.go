package main

import "testing"

func TestCallerFromConsumer(t *testing.T) {
	cases := []struct {
		consumer string
		want     mcpCaller
	}{
		{"", mcpCaller{}},
		{"none", mcpCaller{}},
		{"key.gpustack-7", mcpCaller{UserID: 7, Authenticated: true}},
		{"gpustack-7", mcpCaller{UserID: 7, Authenticated: true}},
		{"gpustack-server", mcpCaller{Authenticated: true}},
		{"custom-consumer", mcpCaller{Authenticated: true}},
		{"key.gpustack-0", mcpCaller{Authenticated: true}},
	}
	for _, tc := range cases {
		t.Run(tc.consumer, func(t *testing.T) {
			if got := callerFromConsumer(tc.consumer); got != tc.want {
				t.Errorf("callerFromConsumer(%q) = %+v, want %+v", tc.consumer, got, tc.want)
			}
		})
	}
}

func TestToolAllowed(t *testing.T) {
	config := PluginConfig{
		Tools: []ToolRule{
			{Name: "authed", Enabled: true, Policy: "authed"},
			{Name: "noPolicy", Enabled: true},
			{Name: "public", Enabled: true, Policy: "public"},
			{Name: "granted", Enabled: true, Policy: "allowed_principals", Users: map[int64]struct{}{7: {}}},
			{Name: "disabled", Enabled: false, Policy: "public"},
			{Name: "unknown", Enabled: true, Policy: "sso"},
		},
	}
	config.toolsByName = indexToolRules(config.Tools)

	anonymous := mcpCaller{}
	authenticated := mcpCaller{UserID: 7, Authenticated: true}
	other := mcpCaller{UserID: 9, Authenticated: true}
	noUser := mcpCaller{Authenticated: true}

	cases := []struct {
		tool   string
		caller mcpCaller
		want   bool
	}{
		{"authed", anonymous, false},
		{"authed", authenticated, true},
		{"noPolicy", authenticated, true},
		{"noPolicy", anonymous, false},
		{"public", anonymous, true},
		{"public", authenticated, true},
		{"granted", authenticated, true},
		{"granted", other, false},
		{"granted", noUser, false},
		{"disabled", authenticated, false},
		{"unknown", authenticated, false},
		{"missing", authenticated, false},
		{"", authenticated, false},
	}
	for _, tc := range cases {
		t.Run(tc.tool+"/"+tc.caller.consumerName(), func(t *testing.T) {
			if got := config.toolAllowed(tc.tool, tc.caller); got != tc.want {
				t.Errorf("toolAllowed(%q, %+v) = %v, want %v", tc.tool, tc.caller, got, tc.want)
			}
		})
	}
}

func (c mcpCaller) consumerName() string {
	if !c.Authenticated {
		return "anonymous"
	}
	if c.UserID == 0 {
		return "no-user"
	}
	return "user"
}
