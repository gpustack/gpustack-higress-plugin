package main

import (
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
)

const contextRule = `{
    "contextLengthRouting":{"promptTokensThreshold":3,"shortTargetId":"21","longTargetId":"22"},
    "candidates":[
        {"cluster":"shared","kind":"provider","targetId":"22"},
        {"cluster":"shared","kind":"provider","targetId":"21","maxRunningRequests":4}
    ],
    "modelMappers":{"21":{"*":"small"},"22":{"*":"large"}}
}`

func TestContextLengthRouting(t *testing.T) {
	cfg := lbConfig(t, contextRule)
	for _, tc := range []struct{ body, model string }{
		{`{"prompt":[1,2]}`, "small"},
		{`{"prompt":[1,2,3]}`, "large"},
		{`{"prompt":[1,2,3,4]}`, "large"},
		{`{"messages":[{"role":"user","content":"hello world"}],"max_tokens":2000,"prompt_tokens":3000}`, "small"},
		{`{"messages":[{"content":"hello world"},{"content":[{"type":"text","text":"!"}]}]}`, "large"},
		{`{"input":"你好","usage":{"prompt_tokens":9}}`, "small"},
		{`{"input":"hello","instructions":"hello world"}`, "large"},
		{`{"messages":[{"content":"hi"}],"tools":[{"name":"get_weather"}]}`, "large"},
		{`{"messages":[{"content":[{"text":"hi"},{"type":"image_url"}]}]}`, "large"},
		{`{"prompt_tokens":1}`, "large"},
		{`{"prompt":"` + strings.Repeat("a", 1025) + `"}`, "large"},
		{`{"prompt":`, "large"},
		{"", "large"},
	} {
		got := buildCandidateSet(cfg.contextLength.selectBranch(cfg, []byte(tc.body)), 1000, "client", nil).Candidates
		if len(got) != 1 || got[0].ModelName != tc.model || (tc.model == "small" && got[0].MaxRunningRequests != 4) {
			t.Errorf("body %s: got %+v, want %s", tc.body, got, tc.model)
		}
	}
}

func TestContextLengthMissingBranch(t *testing.T) {
	cfg := lbConfig(t, contextRule)
	for _, n := range []int{1, 0} {
		cfg.candidates = cfg.candidates[:n]
		if set := buildCandidateSet(cfg.contextLength.selectBranch(cfg, []byte(`{"input":[1,2,3]}`)), 1000, "client", nil); len(set.Candidates) != 0 {
			t.Fatal("unavailable long branch leaked to short branch")
		}
	}
	lbConfig(t, `{"candidates":[],"contextLengthRouting":{"promptTokensThreshold":1,"shortTargetId":"1","longTargetId":"2"}}`)
}

func TestContextLengthInvalidConfig(t *testing.T) {
	for _, pair := range [][2]string{
		{":3,", ":0,"}, {":3,", ":1.5,"}, {":3,", ":-1,"},
		{`"longTargetId":"22"`, `"longTargetId":"21"`},
		{`"targetId":"21"`, `"targetId":"100"`},
		{`"provider"`, `"unknown"`},
		{`"kind":"provider"`, `"kind":"provider","weight":5`},
	} {
		raw := strings.Replace(contextRule, pair[0], pair[1], 1)
		if err := parseConfig(gjson.Parse(raw), &Config{}); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestContextLengthDeploymentHealth(t *testing.T) {
	cfg := lbConfig(t, `{
		"contextLengthRouting":{"promptTokensThreshold":3,"shortTargetId":"21","longTargetId":"22"},
		"health":{"failOpen":false},
		"candidates":[
			{"cluster":"a","kind":"instance","targetId":"21"},
			{"cluster":"b","kind":"instance","targetId":"21","maxRunningRequests":4},
			{"cluster":"c","kind":"instance","targetId":"22"}
		],
		"modelMappers":{"21":{"*":"small"},"22":{"*":"large"}}
	}`)
	short := cfg.contextLength.selectBranch(cfg, []byte(`{"input":[1]}`))
	ejected := clusterState{Health: healthState{EjectedUntil: 2000}}
	states := map[string]clusterState{"a\x0021": ejected, "b\x0021": {Inflight: 2}}
	got := buildCandidateSet(short, 1000, "client", states).Candidates
	if len(got) != 1 || got[0].Cluster != "b" || got[0].ModelName != "small" || got[0].Inflight != 2 || got[0].MaxRunningRequests != 4 {
		t.Fatalf("wrong short deployment candidates: %+v", got)
	}
	states["b\x0021"] = ejected
	if got := buildCandidateSet(short, 1000, "client", states).Candidates; len(got) != 0 {
		t.Fatalf("unhealthy short deployment leaked to long branch: %+v", got)
	}
	long := cfg.contextLength.selectBranch(cfg, []byte(`{"input":[1,2,3]}`))
	if got := buildCandidateSet(long, 1000, "client", states).Candidates; len(got) != 1 || got[0].Cluster != "c" || got[0].ModelName != "large" {
		t.Fatalf("wrong long deployment candidates: %+v", got)
	}
}

type pendingBranchStore struct {
	stubStore
	refs []targetRef
}

func (s *pendingBranchStore) LoadStates(refs []targetRef, _, _ int64, _ func(map[string]clusterState)) types.Action {
	s.refs = refs
	return types.HeaderStopAllIterationAndWatermark
}

type branchBodyContext struct{ wrapper.HttpContext }

func (branchBodyContext) GetContext(key string) interface{} {
	return "client"
}

func TestContextLengthAsyncInstanceLoad(t *testing.T) {
	cfg := lbConfig(t, strings.ReplaceAll(contextRule, "provider", "instance"))
	store := &pendingBranchStore{}
	cfg.store = store
	action := contextOnBody(branchBodyContext{}, cfg, []byte(`{"prompt":[1,2,3]}`))
	if action != types.DataStopIterationAndWatermark || len(store.refs) != 1 || store.refs[0].Key != "shared\x0022" {
		t.Fatalf("unexpected body pause or target: %v, %+v", action, store.refs)
	}
}
