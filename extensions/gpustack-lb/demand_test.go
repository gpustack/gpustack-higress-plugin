package main

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-lb/wire"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmhost "github.com/higress-group/wasm-go/pkg/test"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
)

const (
	clusterA1     = "outbound|80||model-1-11.static"
	clusterB1     = "outbound|80||model-2-21.static"
	clusterRemote = "outbound|443||cluster-3-gateway.dns"
)

// finisherHost runs the plugin with the given candidate set published, the way
// the context role leaves it in filter state.
func finisherHost(t *testing.T) wasmhost.TestHost {
	t.Helper()
	host, status := wasmhost.NewTestHost(json.RawMessage(`{"mode":"finisher"}`))
	if status != types.OnPluginStartStatusOK {
		t.Fatalf("plugin start: %v", status)
	}
	return host
}

func publish(t *testing.T, host wasmhost.TestHost, cands ...Candidate) {
	t.Helper()
	data, _ := json.Marshal(CandidateSet{Candidates: cands})
	if err := host.SetProperty([]string{FilterStateCandidates}, data); err != nil {
		t.Fatal(err)
	}
}

func request(headers ...[2]string) [][2]string {
	return append([][2]string{
		{":method", "POST"}, {":path", "/v1/chat/completions"}, {":authority", "x"},
		{"x-request-id", "r"},
	}, headers...)
}

func header(host wasmhost.TestHost, name string) string {
	for _, h := range host.GetRequestHeaders() {
		if h[0] == name {
			return h[1]
		}
	}
	return ""
}

func gauge(host wasmhost.TestHost, metric, subject string) int64 {
	v, err := host.GetGaugeMetric(demandStat(metric, subject))
	if err != nil {
		return 0
	}
	return int64(v)
}

func counter(host wasmhost.TestHost, metric, subject string) uint64 {
	v, _ := host.GetCounterMetric(demandStat(metric, subject))
	return v
}

// resetHandles drops handles of the previous test's host; in production one VM
// only ever meets one host.
func resetHandles() {
	clear(demandGauges)
	clear(demandCounters)
}

func expect(t *testing.T, host wasmhost.TestHost, metric, subject string, want int64) {
	t.Helper()
	if got := gauge(host, metric, subject); got != want {
		t.Errorf("%s{%s} = %d, want %d", metric, subject, got, want)
	}
}

func TestDemandLastsUntilTheStreamIsDone(t *testing.T) {
	wasmhost.RunGoTest(t, func(t *testing.T) {
		resetHandles()
		host := finisherHost(t)
		defer host.Reset()
		if gauge(host, metricTracking, trackingSubject) == 0 {
			t.Error("a finisher without traffic must still announce itself")
		}

		host.InitHttp()
		publish(t, host, Candidate{Cluster: clusterA1, Kind: KindInstance})
		// A client may not choose the deployment its request is filed under.
		host.CallOnHttpRequestHeaders(request([2]string{originHeader, "model-99"}))
		if got := header(host, originHeader); got != "model-1" {
			t.Errorf("origin header = %q", got)
		}
		// An open SSE stream: headers and chunks arrive, the stream is not done.
		host.CallOnHttpResponseHeaders([][2]string{{":status", "200"}, {"content-type", "text/event-stream"}})
		host.CallOnHttpStreamingResponseBody([]byte("data: x\n\n"), false)
		expect(t, host, metricOriginInflight, "model-1", 1)
		expect(t, host, metricOriginInflight, "model-99", 0)

		// The host runs this hook for a normal end and for a client that hung
		// up half way.
		host.CompleteHttp()
		expect(t, host, metricOriginInflight, "model-1", 0)
		if counter(host, metricOriginStarted, "model-1") != 1 {
			t.Error("one request must count as one start")
		}
	})
}

func TestAFallbackKeepsCountingForItsOrigin(t *testing.T) {
	wasmhost.RunGoTest(t, func(t *testing.T) {
		resetHandles()
		host := finisherHost(t)
		defer host.Reset()
		host.InitHttp()
		publish(t, host, Candidate{Cluster: clusterA1, Kind: KindInstance})
		host.CallOnHttpRequestHeaders(request())
		origin := header(host, originHeader)
		host.CompleteHttp()

		host.InitHttp()
		publish(t, host, Candidate{Cluster: clusterB1, Kind: KindInstance, Fallback: true})
		host.CallOnHttpRequestHeaders(request(
			[2]string{fallbackFromHeader, "route"},
			[2]string{triedClustersHeader, "model-1-11.static"},
			[2]string{originHeader, origin},
		))
		expect(t, host, metricOriginInflight, "model-1", 1)
		expect(t, host, metricOriginInflight, "model-2", 0)
		expect(t, host, metricFallbackInflight, "model-2", 1)
		if n := counter(host, metricFallbackStarted, "model-2"); n != 1 {
			t.Errorf("%s = %d, want 1", metricFallbackStarted, n)
		}
		if counter(host, metricOriginStarted, "model-1") != 1 {
			t.Error("a redirect is not a new arrival")
		}
		host.CompleteHttp()
		expect(t, host, metricOriginInflight, "model-1", 0)
		expect(t, host, metricFallbackInflight, "model-2", 0)
	})
}

func TestARetryWithinTheDeploymentIsNotAFallback(t *testing.T) {
	wasmhost.RunGoTest(t, func(t *testing.T) {
		resetHandles()
		host := finisherHost(t)
		defer host.Reset()
		host.InitHttp()
		publish(t, host, Candidate{Cluster: clusterA1, Kind: KindInstance})
		host.CallOnHttpRequestHeaders(request())
		origin := header(host, originHeader)
		host.CompleteHttp()

		host.InitHttp()
		publish(t, host, Candidate{Cluster: clusterA1, Kind: KindInstance})
		host.CallOnHttpRequestHeaders(request(
			[2]string{fallbackFromHeader, "route"}, [2]string{originHeader, origin},
		))
		expect(t, host, metricOriginInflight, "model-1", 1)
		expect(t, host, metricFallbackInflight, "model-1", 0)
	})
}

func TestARouteWithoutCandidatesIsCounted(t *testing.T) {
	wasmhost.RunGoTest(t, func(t *testing.T) {
		for cluster, deployment := range map[string]string{
			clusterA1:                      "model-1",
			"outbound|80||gpustack.static": "",
			"outbound|443||provider-5.dns": "",
		} {
			resetHandles()
			host := finisherHost(t)
			host.InitHttp()
			if err := host.SetClusterName(cluster); err != nil {
				t.Fatal(err)
			}
			host.CallOnHttpRequestHeaders(request())
			if got := header(host, originHeader); got != deployment {
				t.Errorf("%s: origin %q, want %q", cluster, got, deployment)
			}
			if deployment != "" {
				expect(t, host, metricOriginInflight, deployment, 1)
			}
			host.CompleteHttp()
			host.Reset()
		}
	})
}

func TestACapRejectionIsDemandButNotInflight(t *testing.T) {
	wasmhost.RunGoTest(t, func(t *testing.T) {
		resetHandles()
		host := finisherHost(t)
		defer host.Reset()
		for i := 0; i < 2; i++ {
			host.InitHttp()
			publish(t, host, Candidate{Cluster: clusterA1, Kind: KindInstance, MaxRunningRequests: 1})
			host.CallOnHttpRequestHeaders(request())
		}
		if resp := host.GetLocalResponse(); resp == nil || resp.StatusCode != 429 {
			t.Fatalf("the second request must be refused, got %+v", resp)
		}
		expect(t, host, metricOriginInflight, "model-1", 1)
		if counter(host, metricOriginRejected, "model-1") != 1 {
			t.Error("the refused request must be counted")
		}
		host.CompleteHttp()
		expect(t, host, metricOriginInflight, "model-1", 1)
	})
}

// plainContext stands in for the request context where only the answer matters.
type plainContext struct{ wrapper.HttpContext }

func (plainContext) DisableReroute() {}

func TestNoTargetToReserveIsAnswered(t *testing.T) {
	wasmhost.RunGoTest(t, func(t *testing.T) {
		for _, pick := range []int{reserveExhausted, reserveFailOpen, 1} {
			resetHandles()
			host := finisherHost(t)
			host.InitHttp()
			publish(t, host, Candidate{Cluster: clusterA1, Kind: KindInstance})
			host.CallOnHttpRequestHeaders(request())
			config := Config{rejectStatus: 503, rejectBody: []byte("{}")}
			if got := finalizeSelection(plainContext{}, config, nil, pick, ""); got != types.ActionPause {
				t.Errorf("pick %d: action = %v", pick, got)
			}
			if answer := host.GetLocalResponse(); answer == nil || answer.StatusCode != 503 {
				t.Errorf("pick %d: answer = %+v", pick, answer)
			}
			if got := header(host, targetClusterHeader); got != "" {
				t.Errorf("pick %d: the request still names %q", pick, got)
			}
			host.Reset()
		}
	})
}

func TestTheModelIDNamesADeploymentBehindAnotherGateway(t *testing.T) {
	wasmhost.RunGoTest(t, func(t *testing.T) {
		resetHandles()
		host := finisherHost(t)
		defer host.Reset()
		host.InitHttp()
		publish(t, host, Candidate{Cluster: clusterRemote, Kind: KindInstance, ModelID: "7"})
		host.CallOnHttpRequestHeaders(request())
		expect(t, host, metricOriginInflight, "model-7", 1)
		expect(t, host, metricUpstreamInflight, "cluster-3-gateway.dns", 1)
	})
}

func TestModelIDIsValidated(t *testing.T) {
	for raw, ok := range map[string]bool{`"7"`: true, `null`: true, `7`: false, `"7.x"`: false, `""`: false} {
		var config Config
		err := parseConfig(gjson.Parse(`{"mode":"context","candidates":[{"cluster":"c","modelId":`+raw+`}]}`), &config)
		if (err == nil) != ok {
			t.Errorf("modelId %s: err = %v", raw, err)
		}
	}
}

func TestReadingIsNotDemand(t *testing.T) {
	wasmhost.RunGoTest(t, func(t *testing.T) {
		resetHandles()
		host := finisherHost(t)
		defer host.Reset()
		host.InitHttp()
		publish(t, host, Candidate{Cluster: clusterA1, Kind: KindInstance})
		headers := request()
		for i := range headers {
			if headers[i][0] == ":method" {
				headers[i][1] = "GET"
			}
		}
		host.CallOnHttpRequestHeaders(headers)
		expect(t, host, metricOriginInflight, "model-1", 0)
		if counter(host, metricOriginStarted, "model-1") != 0 {
			t.Error("a GET must not keep a deployment busy")
		}
		host.CompleteHttp()
	})
}

func withMethod(method string, headers ...[2]string) [][2]string {
	all := request(headers...)
	for i := range all {
		if all[i][0] == ":method" {
			all[i][1] = method
		}
	}
	return all
}

func TestRedirectRequiresAKnownDeployment(t *testing.T) {
	wasmhost.RunGoTest(t, func(t *testing.T) {
		for origin, valid := range map[string]bool{
			"model-1":                    true,
			"model-99":                   false, // valid name, never selected here
			"model-1234567890123456789":  true,
			"model-12345678901234567890": false,
			"model-0":                    false,
			"model-01":                   false,
			"model-a8f3":                 false,
			"model-":                     false,
			"model-1-11":                 false,
			"model-1-11.static":          false,
			"model-1 ":                   false,
			"xmodel-1":                   false,
		} {
			resetHandles()
			host := finisherHost(t)
			// Only first-pass selections may introduce these labels.
			addDemand(metricOriginInflight, "model-1", 0)
			addDemand(metricOriginInflight, "model-1234567890123456789", 0)
			host.InitHttp()
			publish(t, host, Candidate{Cluster: clusterB1, Kind: KindInstance, Fallback: true})
			host.CallOnHttpRequestHeaders(request(
				[2]string{fallbackFromHeader, "route"}, [2]string{originHeader, origin},
			))
			want := int64(0)
			if valid {
				want = 1
			}
			expect(t, host, metricOriginInflight, origin, want)
			if _, allocated := demandGauges[demandStat(metricOriginInflight, origin)]; allocated != valid {
				t.Errorf("origin gauge for %q allocated = %v, want %v", origin, allocated, valid)
			}
			// It is served all the same, and counts for who serves it.
			expect(t, host, metricFallbackInflight, "model-2", 1)
			host.CompleteHttp()
			host.Reset()
		}
	})
}

func TestARefusedReadIsNotDemand(t *testing.T) {
	wasmhost.RunGoTest(t, func(t *testing.T) {
		for method, want := range map[string]uint64{"POST": 1, "GET": 0, "HEAD": 0, "OPTIONS": 0} {
			resetHandles()
			host := finisherHost(t)
			full := Candidate{Cluster: clusterA1, Kind: KindInstance, MaxRunningRequests: 1}
			for _, headers := range [][][2]string{request(), withMethod(method)} {
				host.InitHttp()
				publish(t, host, full)
				host.CallOnHttpRequestHeaders(headers)
			}
			if resp := host.GetLocalResponse(); resp == nil || resp.StatusCode != 429 {
				t.Fatalf("%s: the second request must be refused, got %+v", method, resp)
			}
			if got := counter(host, metricOriginRejected, "model-1"); got != want {
				t.Errorf("%s: rejected = %d, want %d", method, got, want)
			}
			host.Reset()
		}
	})
}

func TestOnlyACapacityRefusalIsDemand(t *testing.T) {
	wasmhost.RunGoTest(t, func(t *testing.T) {
		resetHandles()
		host := finisherHost(t)
		defer host.Reset()
		// A job whose instance is gone: another replica does not bring it back.
		host.InitHttp()
		publish(t, host, Candidate{Cluster: clusterA1, Kind: KindInstance})
		pin, _ := json.Marshal(wire.VideoPin{Target: "99", Mode: wire.PinModeSelect})
		if err := host.SetProperty([]string{wire.FilterStateVideoPin}, pin); err != nil {
			t.Fatal(err)
		}
		host.CallOnHttpRequestHeaders(request())
		if resp := host.GetLocalResponse(); resp == nil || resp.StatusCode != 404 {
			t.Fatalf("want 404, got %+v", resp)
		}
		if counter(host, metricOriginRejected, "model-1") != 0 {
			t.Error("a refusal that is not about capacity must not count")
		}
	})
}

// Envoy frees no stat that a plugin defined. An instance is replaced by one with a
// new id at every swap of a pool, so the number of stats must not follow the ids.
func TestInstancesDoNotAddUpToStats(t *testing.T) {
	wasmhost.RunGoTest(t, func(t *testing.T) {
		resetHandles()
		host := finisherHost(t)
		defer host.Reset()
		serve := func(service string) {
			host.InitHttp()
			publish(t, host, Candidate{Cluster: "outbound|80||" + service, Kind: KindInstance})
			host.CallOnHttpRequestHeaders(request())
			host.CompleteHttp()
		}
		serve("model-1-10.static")
		before := len(demandGauges) + len(demandCounters)
		for id := 11; id < 200; id++ {
			serve(fmt.Sprintf("model-1-%d.static", id))
			serve(fmt.Sprintf("model-1-%d-dp1.static", id))
		}
		if after := len(demandGauges) + len(demandCounters); after != before {
			t.Errorf("%d stats became %d", before, after)
		}
	})
}

// There is one per deployment, and readers ask for it by its name.
func TestTheEntryOfADeploymentIsCountedByItself(t *testing.T) {
	wasmhost.RunGoTest(t, func(t *testing.T) {
		resetHandles()
		host := finisherHost(t)
		defer host.Reset()
		host.InitHttp()
		publish(t, host, Candidate{Cluster: "outbound|80||model-1-0.static", Kind: KindInstance})
		host.CallOnHttpRequestHeaders(request())
		expect(t, host, metricUpstreamInflight, "model-1-0.static", 1)
		if counter(host, metricUpstreamStarted, "model-1-0.static") != 1 {
			t.Error("the start must be counted")
		}
	})
}

// Envoy counts a request for an instance once it is sent on. Until its body is
// complete that has not happened, and nobody else knows it is coming.
func TestAnUploadCountsUntilItsBodyIsComplete(t *testing.T) {
	wasmhost.RunGoTest(t, func(t *testing.T) {
		type step func(host wasmhost.TestHost)
		half := func(host wasmhost.TestHost) { host.CallOnHttpStreamingRequestBody([]byte("{"), false) }
		rest := func(host wasmhost.TestHost) { host.CallOnHttpStreamingRequestBody([]byte("}"), true) }
		answer := func(host wasmhost.TestHost) { host.CallOnHttpResponseHeaders([][2]string{{":status", "200"}}) }
		json_ := [2]string{"content-type", "application/json"}
		read := `{"lengthBytes":3}`
		for _, c := range []struct {
			name    string
			method  string
			headers [][2]string
			router  string
			model   string
			onLB    bool
			during  int64
			end     step
		}{
			{"passed on", "POST", [][2]string{json_}, "", "", true, 1, rest},
			{"without load balancing", "POST", [][2]string{json_}, "", "", false, 1, rest},
			{"model name rewritten", "POST", [][2]string{json_}, "", "other", true, 1, rest},
			{"binary", "POST", [][2]string{{"content-type", "application/octet-stream"}}, "", "", true, 1, answer},
			{"client gave up", "POST", [][2]string{json_}, "", "", true, 1, nil},
			{"read by the router", "POST", [][2]string{json_}, read, "", true, 0, rest},
			{"redirected", "POST", [][2]string{json_, {fallbackFromHeader, "route"}}, "", "", true, 0, rest},
			{"websocket", "GET", [][2]string{{"connection", "Upgrade"}, {"upgrade", "websocket"}}, "", "", true, 0, nil},
		} {
			resetHandles()
			host := finisherHost(t)
			host.InitHttp()
			if c.onLB {
				publish(t, host, Candidate{Cluster: clusterA1, Kind: KindInstance, ModelName: c.model})
			} else if err := host.SetClusterName(clusterA1); err != nil {
				t.Fatal(err)
			}
			if c.router != "" {
				if err := host.SetProperty([]string{FilterStateRequestContext}, []byte(c.router)); err != nil {
					t.Fatal(err)
				}
			}
			host.CallOnHttpRequestHeaders(withMethod(c.method, c.headers...), wasmhost.WithEndOfStream(false))
			half(host)
			if got := gauge(host, metricUploading, "model-1"); got != c.during {
				t.Errorf("%s: %d while the body arrives, want %d", c.name, got, c.during)
			}
			// Without an end the stream is all that ends.
			if c.end != nil {
				c.end(host)
				if got := gauge(host, metricUploading, "model-1"); got != 0 {
					t.Errorf("%s: %d afterwards", c.name, got)
				}
			}
			host.CompleteHttp()
			if got := gauge(host, metricUploading, "model-1"); got != 0 {
				t.Errorf("%s: %d once the stream is done", c.name, got)
			}
			host.Reset()
		}
	})
}
