package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
)

// requestHeadersFor runs the request-headers phase for one upstream and returns
// all values each header has afterwards. No cluster sets no cluster_name.
func requestHeadersFor(t *testing.T, config, cluster string, body bool, sent ...[2]string) map[string][]string {
	t.Helper()
	host, status := wasmtest.NewTestHost(json.RawMessage(config))
	if status != types.OnPluginStartStatusOK {
		t.Fatalf("plugin start: %v", status)
	}
	defer host.Reset()
	if cluster != "" {
		if err := host.SetProperty([]string{"cluster_name"}, []byte(cluster)); err != nil {
			t.Fatal(err)
		}
	}
	host.CallOnHttpRequestHeaders(append([][2]string{
		{":authority", "gateway"}, {":method", "POST"}, {":path", "/v1/chat/completions"},
		{"content-type", "application/json"},
	}, sent...), wasmtest.WithEndOfStream(!body))
	got := map[string][]string{}
	for _, h := range host.GetRequestHeaders() {
		name := strings.ToLower(h[0])
		got[name] = append(got[name], h[1])
	}
	return got
}

// Only the entry of a deployment gets its secret, also after an internal
// redirect, which starts with the headers of the pass before it. The entry does
// not get the headers of the server.
func TestOnlyTheEntryGetsItsSecret(t *testing.T) {
	const auth, entry = "x-gpustack-auth-token", "x-gpustack-entry-token"
	const config = `{
		"header_add": {"X-GPUStack-Auth-Token": "gateway-secret"},
		"entry_header_add": {"X-GPUStack-Entry-Token": "entry-secret"}
	}`
	for cluster, want := range map[string][]string{
		"outbound|80||model-7-0.static":             {"entry-secret"},
		"outbound|80||model-7-0.dns":                {"entry-secret"},
		"outbound|80||model-7-0-dp0.static":         nil,
		"outbound|80||model-7-1.static":             nil,
		"outbound|80||model-7-10.static":            nil,
		"outbound|443||provider-7.dns":              nil,
		"outbound|80||provider-0.static":            nil,
		"outbound|80||gpustack.static":              nil,
		"outbound|80||other.apps.svc.cluster.local": nil,
		"": nil,
	} {
		for _, body := range []bool{true, false} {
			for _, sent := range [][][2]string{nil, {{entry, "of the previous pass"}}} {
				got := requestHeadersFor(t, config, cluster, body, sent...)
				if !reflect.DeepEqual(got[entry], want) {
					t.Errorf("%q (body %v): the entry's secret is %q, want %q", cluster, body, got[entry], want)
				}
				if want != nil && got[auth] != nil {
					t.Errorf("%q (body %v) also got the headers of the server", cluster, body)
				}
			}
		}
	}
	got := requestHeadersFor(t, config, "outbound|80||gpustack.static", true)
	if !reflect.DeepEqual(got[auth], []string{"gateway-secret"}) {
		t.Errorf("the server got %q", got[auth])
	}
}

// One name in both maps, written differently: the upstream gets the value meant
// for it, and it is not lost to the removal of the other.
func TestSameNameInBothMaps(t *testing.T) {
	const config = `{"header_add": {"X-Proof": "server"}, "entry_header_add": {"x-proof": "entry"}}`
	for cluster, want := range map[string][]string{
		"outbound|80||gpustack.static":  {"server"},
		"outbound|80||model-7-0.static": {"entry"},
		"outbound|443||api.example.com": nil,
	} {
		got := requestHeadersFor(t, config, cluster, true, [2]string{"x-proof", "old"})["x-proof"]
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s got %q, want %q", cluster, got, want)
		}
	}
}

// Every pass of a request that is redirected internally starts with the headers
// of the pass before it, and each upstream gets only the headers meant for it.
func TestAddedHeadersAreWrittenAnewOnEveryPass(t *testing.T) {
	const added, entry = "x-gpustack-auth-token", "x-gpustack-entry-token"
	const config = `{
		"header_add": {"X-GPUStack-Auth-Token": "server"},
		"entry_header_add": {"X-GPUStack-Entry-Token": "entry"}
	}`
	passes := []struct {
		cluster string
		want    map[string][]string
	}{
		{"outbound|80||gpustack.static", map[string][]string{added: {"server"}}},
		{"outbound|443||api.example.com", map[string][]string{}},
		{"outbound|80||gpustack.static", map[string][]string{added: {"server"}}},
		{"outbound|80||model-7-0.static", map[string][]string{entry: {"entry"}}},
		{"outbound|80||other.apps.svc.cluster.local", map[string][]string{}},
		{"outbound|80||gpustack.dns", map[string][]string{added: {"server"}}},
		{"", map[string][]string{}},
	}
	for _, rename := range []func(string) string{strings.ToLower, strings.ToUpper} {
		for _, body := range []bool{true, false} {
			sent := [][2]string{{"x-of-the-client", "kept"}}
			for i, pass := range passes {
				got := requestHeadersFor(t, config, pass.cluster, body, sent...)
				if !reflect.DeepEqual(got["x-of-the-client"], []string{"kept"}) {
					t.Errorf("pass %d: the client's own header is %q", i, got["x-of-the-client"])
				}
				sent = [][2]string{{"x-of-the-client", "kept"}}
				for _, name := range []string{added, entry} {
					if !reflect.DeepEqual(got[name], pass.want[name]) {
						t.Errorf("pass %d to %q (body %v): %s is %q, want %q", i, pass.cluster, body, name, got[name], pass.want[name])
					}
					for _, value := range got[name] {
						sent = append(sent, [2]string{rename(name), value})
					}
				}
			}
		}
	}
}
