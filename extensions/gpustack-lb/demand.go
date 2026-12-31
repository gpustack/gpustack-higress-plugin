package main

import (
	"regexp"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/wasm-go/pkg/wrapper"
)

// Demand metrics: how many requests each deployment is asked to serve and how
// many each instance is serving, for autoscaling and for draining an instance.
//
// They are Envoy stats rather than a read of the state store. The store is
// per process or in redis and is only there on LB routes; a stat is shared by
// all worker threads of one Envoy process, is updated atomically, needs no
// round trip, and leaves with the normal Prometheus scrape. Several gateway
// replicas are added up by the query.
//
// A request counts from the selection until its stream is done. That hook
// fires for a finished SSE stream, an upstream failure and a client that hung
// up alike.
//
// **Demand belongs to the deployment the request was first sent to.** A
// fallback is an internal redirect that runs this filter once per attempt, so
// the first attempt records its deployment in originHeader and every later
// one keeps counting for it. Otherwise the demand for a failing deployment
// would drop to zero at the very moment it needs capacity. What a deployment
// serves on behalf of others is counted apart, so that it can scale for it
// without the request being counted twice for either.

// originHeader carries the origin deployment across internal redirects, like
// triedClustersHeader. The first pass always overwrites it. It is the gateway's
// own header, so the gateway takes it off what clients send.
const originHeader = "x-gpustack-lb-origin"

const (
	// Gauge, per deployment: unfinished requests first sent to it.
	metricOriginInflight = "lb_origin_inflight"
	// Gauge, per deployment: unfinished requests it serves for another one.
	metricFallbackInflight = "lb_fallback_inflight"
	// Counters, per deployment: requests admitted, and requests answered with
	// the cap rejection.
	metricOriginStarted  = "lb_origin_started"
	metricOriginRejected = "lb_origin_rejected"
	// Counter, per deployment: requests it was given for another one. A short
	// one is over before a scrape sees it in the gauge.
	metricFallbackStarted = "lb_fallback_started"
	// Gauge, per deployment: requests an instance of it was chosen for while their
	// body was still on its way. Envoy counts what reached each instance itself, as
	// envoy_cluster_upstream_rq_*, and frees that with the instance's cluster. It
	// does not see these yet.
	metricUploading = "lb_uploading_inflight"
	// Gauge and counter, per upstream service that is no instance: the entry of a
	// deployment (model-<id>-0), or another gateway.
	metricUpstreamInflight = "lb_upstream_inflight"
	metricUpstreamStarted  = "lb_upstream_started"
	// Gauge, always present once the finisher runs. It lets a reader tell "no
	// request so far" from "this gateway does not report": a stat does not
	// exist before its first update.
	metricTracking  = "lb_tracking"
	trackingSubject = "all"

	ctxKeyDemand = "gpustack_lb_demand"
)

// demand is what one stream holds and has to give back.
type demand struct {
	origin   string
	fallback string
	// uploading is given back once the body is complete, before the rest.
	uploading string
	upstream  string
}

// deploymentPattern reads the deployment out of an instance's service name.
// It is the naming wire.DefaultTargetPatterns relies on.
var deploymentPattern = regexp.MustCompile(`^(model-\d+)-\d+`)

// instancePattern tells the endpoint of an instance from the entry of its
// deployment. Instances come and go with new ids all the time, and Envoy never
// frees a stat that was defined here, so none may be named after one.
var instancePattern = regexp.MustCompile(`^(model-\d+)-[1-9]`)

// originPattern is a deployment's whole name, with an id a database can have.
// Every value that passes becomes a stat, and Envoy never frees one.
var originPattern = regexp.MustCompile(`^model-[1-9]\d{0,18}$`)

// modelIDPattern is the form candidates[].modelId has to take.
var modelIDPattern = regexp.MustCompile(`^\d+$`)

// deploymentOf names the deployment behind a service, "" when the service is
// not a model instance.
func deploymentOf(modelID, service string) string {
	if modelID != "" {
		return "model-" + modelID
	}
	if m := deploymentPattern.FindStringSubmatch(service); m != nil {
		return m[1]
	}
	return ""
}

var subjectSanitizer = regexp.MustCompile(`[^a-zA-Z0-9_.-]`)

// demandStat spells a stat name so that Higress's own tag extractor
// (`^wasmcustom\..*?\.upstream\.((.*?)\.)model`) turns the subject into the
// label ai_cluster. Prometheus then sees, for instance,
//
//	gpustack_upstream_model_lb_origin_inflight{ai_cluster="model-12"}
func demandStat(metric, subject string) string {
	return "gpustack.upstream." + subjectSanitizer.ReplaceAllString(subject, "_") + ".model." + metric
}

// Handles are owned by the host and valid for the life of the VM.
var (
	demandGauges   = map[string]proxywasm.MetricGauge{}
	demandCounters = map[string]proxywasm.MetricCounter{}
)

func addDemand(metric, subject string, offset int64) {
	if subject == "" {
		return
	}
	stat := demandStat(metric, subject)
	gauge, ok := demandGauges[stat]
	if !ok {
		gauge = proxywasm.DefineGaugeMetric(stat)
		demandGauges[stat] = gauge
	}
	gauge.Add(offset)
}

func countDemand(metric, subject string) {
	if subject == "" {
		return
	}
	stat := demandStat(metric, subject)
	counter, ok := demandCounters[stat]
	if !ok {
		counter = proxywasm.DefineCounterMetric(stat)
		demandCounters[stat] = counter
	}
	counter.Increment(1)
}

// announceTracking publishes metricTracking. Its value has no meaning.
func announceTracking() {
	addDemand(metricTracking, trackingSubject, 1)
}

// trackDemand starts counting this request. cluster is the Envoy cluster it
// goes to; modelID is the candidate's, and may be empty.
func trackDemand(ctx wrapper.HttpContext, modelID, cluster string) {
	service, err := clusterServiceName(cluster)
	if err != nil {
		return
	}
	deployment := deploymentOf(modelID, service)
	redirected := ctx.GetBoolContext(ctxKeyIsFallback, false)
	if deployment == "" && !redirected {
		// Neither a model nor a continuation of one: the console, or a
		// provider. Whatever origin the client claims is dropped.
		_ = proxywasm.RemoveHttpRequestHeader(originHeader)
		return
	}

	work := asksForWork()
	held := demand{origin: deployment}
	if redirected {
		held.origin = redirectOrigin()
		if deployment != held.origin {
			held.fallback = deployment
		}
	} else {
		_ = proxywasm.ReplaceHttpRequestHeader(originHeader, deployment)
		if work {
			countDemand(metricOriginStarted, held.origin)
		}
	}
	if !work {
		held.origin, held.fallback = "", ""
	}
	countDemand(metricFallbackStarted, held.fallback)
	if m := instancePattern.FindStringSubmatch(service); m != nil {
		if bodyPending(ctx) {
			held.uploading = m[1]
		}
	} else if deployment != "" {
		held.upstream = service
		countDemand(metricUpstreamStarted, service)
	}

	held.add(1)
	ctx.SetContext(ctxKeyDemand, held)
}

// asksForWork tells a request that needs capacity from one that only reads: a
// GET polls a job or probes an endpoint, and must not keep an idle deployment
// from being idle. It still counts for the instance that has to finish it.
func asksForWork() bool {
	method, err := proxywasm.GetHttpRequestHeader(":method")
	return err != nil || !readOnlyMethod(method)
}

func readOnlyMethod(method string) bool {
	return method == "GET" || method == "HEAD" || method == "OPTIONS"
}

// An internal redirect stays on the same worker. Its origin may have been
// excluded from the new candidate set, but the first pass already opened
// its gauge in this VM. Never allocate a new gauge from a redirect header.
func redirectOrigin() string {
	v, err := proxywasm.GetHttpRequestHeader(originHeader)
	if err != nil || !originPattern.MatchString(v) {
		return ""
	}
	if _, known := demandGauges[demandStat(metricOriginInflight, v)]; !known {
		return ""
	}
	return v
}

func (d demand) add(offset int64) {
	addDemand(metricOriginInflight, d.origin, offset)
	addDemand(metricFallbackInflight, d.fallback, offset)
	addDemand(metricUploading, d.uploading, offset)
	addDemand(metricUpstreamInflight, d.upstream, offset)
}

// bodyPending tells whether the client may still be sending the body. The router
// reads the body of a model route to its end before this filter runs, and says so;
// a redirect replays one that was complete. What is left are requests of a
// generic-proxy route. A connection that stays open both ways has no end to wait for.
func bodyPending(ctx wrapper.HttpContext) bool {
	if !ctx.HasRequestBody() || ctx.IsWebsocket() || ctx.GetBoolContext(ctxKeyIsFallback, false) {
		return false
	}
	method, _ := proxywasm.GetHttpRequestHeader(":method")
	if readOnlyMethod(method) || method == "CONNECT" {
		return false
	}
	rc, ok := readRequestContext()
	return !ok || rc.LengthBytes == nil
}

// passBody lets the body through unread. The chunks of an upload are still
// followed, to learn when it ends. The SDK does not show a binary one, which ends
// with the answer instead.
func passBody(ctx wrapper.HttpContext) {
	if held, ok := ctx.GetContext(ctxKeyDemand).(demand); !ok || held.uploading == "" {
		ctx.DontReadRequestBody()
	}
}

// uploadDone ends the count of an upload; from here on Envoy counts the request.
func uploadDone(ctx wrapper.HttpContext) {
	held, ok := ctx.GetContext(ctxKeyDemand).(demand)
	if !ok || held.uploading == "" {
		return
	}
	addDemand(metricUploading, held.uploading, -1)
	held.uploading = ""
	ctx.SetContext(ctxKeyDemand, held)
}

// releaseDemand ends the count. The context is cleared, so a second call for
// the same stream gives nothing back twice.
func releaseDemand(ctx wrapper.HttpContext) {
	held, ok := ctx.GetContext(ctxKeyDemand).(demand)
	if !ok {
		return
	}
	ctx.SetContext(ctxKeyDemand, nil)
	held.add(-1)
}

// countRejection records a request turned away because every candidate was at
// its cap. It is demand the in-flight gauge cannot show. A later pass of a
// request that was already admitted once is not new demand, and neither is one
// that only reads.
//
// It is the only refusal counted here. A request refused for its key or its path
// (401, 403, 400, 404) ends in a filter before this one, and more replicas would
// not have served it.
func countRejection(ctx wrapper.HttpContext, preferred *Candidate) {
	if ctx.GetBoolContext(ctxKeyIsFallback, false) || !asksForWork() {
		return
	}
	service, _ := clusterServiceName(preferred.Cluster)
	countDemand(metricOriginRejected, deploymentOf(preferred.ModelID, service))
}
