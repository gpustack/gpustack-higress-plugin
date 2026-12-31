// gpustack-ext-auth authenticates GPUStack API keys at the gateway and defers
// authorization to the GPUStack server.
//
// It plays the role upstream Higress ext-auth plays today, but splits the two
// halves of /token-auth apart. Authentication is a pure function of the
// credential over a small, slowly-changing table, so it is pushed down here.
// Authorization spans key scope, user RBAC and route policy with no single
// invalidation signal, so it stays on the server and is asked afresh per
// request -- except where the verdict collapses into facts the gateway already
// holds, which is what localSkipConsumer decides. Written against the upstream
// plugin rather than forked from it -- the request/response header contract is
// upstream's, the rest is not.

package main

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/log"
	"github.com/higress-group/wasm-go/pkg/wrapper"
)

const pluginName = "gpustack-ext-auth"

// The policy values the plugin understands, all of them route policies whose
// verdict the gateway can reproduce.
//
// Every other policy is the server's business. `allowed_principals` turns on
// per-principal grants the gateway holds no copy of, and a value from a server
// newer than this build means nothing here at all -- neither matches, so both
// fall through to the authorization call. That is the same rollback-safe rule
// the digest prefixes follow: a value this build cannot name costs a round
// trip, never a wrong verdict.
const (
	accessPolicyPublic    = "public"
	accessPolicyAuthed    = "authed"
	accessPolicyAuthedMcp = "authed_mcp"
)

// anonymousConsumer is what the server records for a request it could not
// authenticate. Must stay byte-identical to the literal in routes/token.py,
// since it lands in the access log next to consumers the server produced.
const anonymousConsumer = "none"

// Response-code detail suffixes. They surface in the access log as
// `via_wasm::...gpustack-ext-auth.<detail>`, which is the only way to tell
// which branch rejected a request after the fact.
const (
	detailUnauthorized = "gpustack-ext-auth.unauthorized"
	detailBadSecret    = "gpustack-ext-auth.local_secret_mismatch"
	detailNotReady     = "gpustack-ext-auth.authz_not_configured"
	// detailFallbackMarkerExpired is the redirect pass refused because its
	// marker had expired: distinct from unauthorized so that a valid API key
	// is never read as the cause (gpustack/gpustack#7177).
	detailFallbackMarkerExpired = "gpustack-ext-auth.fallback_marker_expired"
)

// expiredMarkerBody is the refusal body for detailFallbackMarkerExpired, in the
// server's own error shape so a client parses it the same way.
var expiredMarkerBody = []byte(`{"code":503,"reason":"Service Unavailable","message":"the fallback could not re-establish the caller: the request outlived its auth marker"}`)

// nonEmptyRejectionBody is substituted when a rejection would otherwise carry
// no body at all. Envoy's local-reply path treats headers-plus-end_stream with
// a nil body as degenerate under some filter chains: the reply is queued and
// never flushed, and the client sees a bare disconnect (bytes_sent=0,
// response_flags=DC) instead of the status we chose. Always send something.
var nonEmptyRejectionBody = []byte(`{"error":{"message":"Invalid authentication credentials","type":"invalid_request_error","code":401}}`)

// warnedGlobalAccessPolicy keeps the report of a dropped global access_policy
// to one line per VM. Per-worker duplication is acceptable; a line per request
// is not.
var warnedGlobalAccessPolicy bool

// warnedRequestPriorityDefault is the once-per-VM guard for the unreadable
// request_priority_default warning, on the same reasoning.
var warnedRequestPriorityDefault bool

func main() {}

func init() {
	wrapper.SetCtx(
		pluginName,
		// Two-level config: defaultConfig carries shared state, each rule lays
		// its own fields over it. Upstream uses the flat ParseConfig, which has
		// no merge step and so cannot express "global key table, per-route
		// policy".
		wrapper.ParseOverrideConfig(parseGlobalConfig, parseOverrideRuleConfig),
		wrapper.ProcessRequestHeaders(onHttpRequestHeaders),
	)
}

// identityState is how far local authentication got.
type identityState int

const (
	// identityUnresolved means the plugin could not name the caller. Not a
	// rejection: the credential travels with the authorization call and the
	// server does both jobs, exactly as it does today.
	identityUnresolved identityState = iota
	// identityResolved means the credential verified against the local key
	// table, so the call can assert an identity instead of forwarding a secret.
	identityResolved
	// identityRejected means the key is known and the secret is wrong. The
	// table held everything needed to decide, so deciding here keeps a
	// credential-stuffing client from turning into server load.
	identityRejected
)

// identitySource records which tier named the caller. Carried for logging: on a
// fallback pass the marker is the only tier that can succeed, so "which tier"
// is the first thing worth knowing when one misbehaves.
type identitySource int

const (
	sourceNone identitySource = iota
	sourceMarker
	sourceKeys
	sourceCache
	sourceAnonymous
)

func (s identitySource) String() string {
	switch s {
	case sourceMarker:
		return "marker"
	case sourceKeys:
		return "key table"
	case sourceCache:
		return "verification cache"
	case sourceAnonymous:
		return "no credential"
	}
	return "unresolved"
}

type identity struct {
	State  identityState
	Source identitySource

	// Exactly one of AccessKey / Ref is set on a resolved identity: an access
	// key answers from `keys`, a ref from `refs`.
	AccessKey string
	Ref       string
	UserID    int64

	// Anonymous marks a request that carries no credential at all on a public
	// route. It is a resolved identity in the sense that matters -- the server's
	// answer for it is fixed, so there is nothing to ask -- but it names nobody,
	// so it must never be asserted to the server and must never be honoured off
	// a public route.
	Anonymous bool

	// Consumer is set only when the identity came from a marker, which carries
	// the value the server itself produced. Everywhere else the consumer is the
	// server's to supply on the authorization response.
	Consumer string

	// MarkerRejected records that a marker header was present but produced no
	// identity -- a bad signature, a model mismatch, or an entry no longer in
	// the tables. Reported rather than logged in place, for the same reason as
	// DigestUnusable. Worth surfacing because the silent fallthrough otherwise
	// hides a signing-key mismatch between the server and the gateway, or
	// between two gateway pods.
	MarkerRejected bool

	// MarkerExpired records that the marker on the request carries this
	// plugin's own signature and is past its `exp`. Narrower than
	// MarkerRejected on purpose: a marker that merely failed to verify may
	// be the server's, which the server can still accept, while one this
	// plugin signed and that has expired can be honoured by nobody. Read on
	// the request path to refuse the pass explicitly instead of sending the
	// server a credential it will reject (gpustack/gpustack#7177).
	MarkerExpired bool

	// DigestUnusable records that a key entry matched but carried a digest
	// this build cannot check. Reported rather than logged in place so that
	// resolveIdentity stays free of host calls: wasm-go's log package
	// dereferences a package-level logger that only SetCtx installs, so a
	// single log line inside the pure core would make it unreachable from a
	// unit test. Worth surfacing because it means either a corrupted column or
	// a server that has moved to a digest algorithm this gateway predates.
	DigestUnusable bool
}

// requestInfo is the request metadata the authorization call needs, lifted out
// of the proxy context so header building stays a pure function.
type requestInfo struct {
	Method    string
	Path      string
	Host      string
	Scheme    string
	RouteName string
}

func onHttpRequestHeaders(ctx wrapper.HttpContext, config PluginConfig) types.Action {
	ctx.DontReadRequestBody()

	// The safety gate. Routes outside this list belong to someone else -- other
	// tenants on a shared gateway, the control-plane mirror ingress -- and must
	// pass through untouched.
	// Held rather than read twice: the debug log below wants it too, and its
	// arguments are evaluated whether or not the level is enabled, so calling
	// again there would cost a host call on every authorized request.
	routeName := currentRouteName()
	if !matchesRoute(config.RouteMatchRegexes, routeName) {
		return types.ActionContinue
	}
	// Resolve the policy the request runs under. In the per-route matchRules
	// mode the rule matcher has already set AccessPolicy; in the flattened mode
	// the matched rule carries id lists instead and the policy is a function of
	// the route name. effectiveAccessPolicy folds the two -- explicit rule
	// policy first, then the lists -- so every branch below reads one policy,
	// the way it reads one route name. The request path is not an input: a
	// route without a rule or a listed id authorizes at the server.
	config.AccessPolicy = resolveAccessPolicy(config, routeName)
	// The header list is resolved against the same route name, for the same
	// reason: the local skip, the authorization callback and the failure path
	// all rewrite headers through one list, and none of them sees the route.
	config.UpstreamRequest.HeadersToRemove = resolveHeadersToRemove(config, routeName)

	// The plugin rewrites headers that other filters may route on, and the
	// authorization dispatch is async, so pin the route before either happens.
	ctx.DisableReroute()

	// One line per VM, on the same reasoning as warnedMissingConnection. A
	// policy in defaultConfig is a reconciler bug, and the symptom it would
	// otherwise produce -- nothing, because the value is dropped -- gives an
	// operator who wrote it no way to find out it did not take. Worth saying
	// once; a line per request is not.
	if config.AccessPolicyInGlobalBlock && !warnedGlobalAccessPolicy {
		warnedGlobalAccessPolicy = true
		log.Warnf("%s: defaultConfig declared an access_policy and it was ignored; "+
			"a policy names one route, while the global block is inherited by every one of them",
			pluginName)
	}
	// Same shape, for a default priority that was declared but not readable:
	// the symptom of the drop is only that the fallback never happens.
	if config.LocalAuth.RequestPriorityDefaultInvalid && !warnedRequestPriorityDefault {
		warnedRequestPriorityDefault = true
		log.Warnf("%s: local_auth.request_priority_default is not a 32-bit integer and was ignored; "+
			"requests without a priority keep running at the baseline", pluginName)
	}

	// Drop any client-supplied caller identity before anything else can read it.
	// Every path below either replaces this header with an authoritative value
	// or does not touch it, so without this a client that sends its own
	// x-mse-consumer would have it survive to the model on any path that leaves
	// it unset -- and that value feeds access-log attribution and the
	// consumer dimension of rate limiting. Today the server answers with a
	// consumer on every 200, so the gap never opens in practice; removing it
	// here means correctness does not depend on that staying true.
	_ = proxywasm.RemoveHttpRequestHeader(headerConsumer)
	// Same reasoning for the request priority: ai-proxy turns this header
	// into the backend's scheduling input, so a client that could supply it
	// would be scheduling itself ahead of everyone. Every path below either
	// writes an authoritative value or leaves the header absent; on the
	// server-authorised path the server's own copy arrives later through
	// allowed_upstream_headers.
	_ = proxywasm.RemoveHttpRequestHeader(headerRequestPriority)
	// Same reasoning for the key id: a client that could choose it could file
	// its usage under another key's row. The server's copy arrives later as a
	// hard-coded relay exception, and the local-skip path stamps it from the
	// entry; nothing else ever writes it.
	_ = proxywasm.RemoveHttpRequestHeader(headerAPIKeyID)

	if !config.Authz.ready() {
		log.Errorf("%s: authz endpoint is not configured; failing closed", pluginName)
		_ = sendResponse(config.StatusOnError, detailNotReady, nil, nonEmptyRejectionBody)
		return types.ActionPause
	}

	requestHeaders, err := proxywasm.GetHttpRequestHeaders()
	if err != nil {
		log.Errorf("%s: failed to read request headers: %v", pluginName, err)
		_ = sendResponse(config.StatusOnError, detailNotReady, nil, nonEmptyRejectionBody)
		return types.ActionPause
	}

	// Read once and threaded: the redirect pass both verifies a marker and
	// mints a fresh one, so resolving it per use would double the host calls.
	conn := downstreamConnection()
	// One clock for the whole synchronous path. Every expiry compared here --
	// the tiers', the skip decision's re-read of the same entry, the marker's --
	// has to be answered against a single instant, or an entry can be live for
	// one of them and dead for the next.
	now := time.Now()
	id := resolveIdentity(config, requestHeaders, conn, now)
	if id.MarkerRejected {
		log.Debugf("%s: an auth marker was present but did not verify; falling back to the credential",
			pluginName)
	}
	// A marker this plugin signed, now expired, with nothing left to name
	// the caller from. Only a redirect pass can get here: the marker rides
	// the upstream request and never reaches the client, so this is the
	// request's second pass, by which time ai-proxy has replaced
	// `Authorization` and no tier below the marker can succeed. Forwarding to
	// the server would send it the provider credential and bring back a 401
	// for a client whose API key is perfectly valid -- the wrong verdict, and
	// a misleading one. Refuse here, with a status that says what failed.
	//
	// Not extended to a public route, where the caller need not be named:
	// the server lets an unrecognised credential through, and this plugin
	// must not be stricter than the route's own policy. And gated on the
	// redirect marker, so a first-pass request that merely carries a stale
	// marker -- a replayed one, beside a cookie or a key the tables have not
	// seen -- still goes to the server as before. The marker is an ordinary
	// request header; a client that sets it only earns this refusal for its
	// own request.
	//
	// The refusal is the intended outcome rather than a gap. See markerTTL
	// for why the marker is not made to live as long as a stalled request.
	if id.MarkerExpired && id.State == identityUnresolved && config.AccessPolicy != accessPolicyPublic &&
		extractHeader(requestHeaders, headerFallbackFrom) != "" {
		log.Warnf("%s: %s: fallback pass presented an auth marker past its expiry; refusing the redirect",
			pluginName, routeName)
		_ = sendResponse(http.StatusServiceUnavailable, detailFallbackMarkerExpired, nil, expiredMarkerBody)
		return types.ActionPause
	}
	if id.DigestUnusable {
		log.Warnf("%s: unusable secret_key_digest for access key %s; deferring to the server",
			pluginName, id.AccessKey)
	}
	if id.State == identityRejected {
		if config.AccessPolicy == accessPolicyPublic {
			// Never be stricter than the route's own policy. On a public route
			// authentication is not a precondition -- the server lets an
			// unrecognised credential through and simply records the consumer as
			// 'none' -- so rejecting here would break a caller whose key merely
			// has a typo. The reason for rejecting locally does not apply either:
			// it exists to keep credential stuffing off the server, and the same
			// client can reach this model carrying no credential at all.
			id = identity{State: identityUnresolved}
		} else {
			// A synchronous local reply must be followed by ActionPause
			// (HeaderStopIteration), not HeaderStopAllIterationAndWatermark: the
			// latter is the async-wait shape and parks the response under a
			// watermark waiting for a resume that will never come.
			_ = sendResponse(http.StatusUnauthorized, detailBadSecret, nil, nonEmptyRejectionBody)
			return types.ActionPause
		}
	}

	model := extractHeader(requestHeaders, headerLLMModel)
	if consumer, ok := localSkipConsumer(config, id, model, now); ok {
		return skipAuthz(config, id, consumer, model, conn, now)
	}

	// Debug rather than Info: this fires on every request that does call the
	// server, where wasm-go already logs the call itself. The skip path logs at
	// the same level for symmetry -- see skipAuthz, where it is the only trace a
	// request leaves in the plugin's own logs.
	log.Debugf("%s: authorizing %s via the server (%s) on %s from %s",
		pluginName, describeCaller(id), describeForm(id), routeName, conn)

	info := requestInfo{
		Method:    ctx.Method(),
		Path:      ctx.Path(),
		Host:      ctx.Host(),
		Scheme:    ctx.Scheme(),
		RouteName: routeName,
	}
	return dispatchAuthz(config, info, requestHeaders, id, conn)
}

// downstreamConnection identifies the client connection this request arrived
// on, as `<ip>:<port>`, empty when the property cannot be read.
//
// Not a header: it is the peer address of the socket, so a client can neither
// set it nor choose it. That is the whole reason a marker can be bound to it.
//
// Per-connection rather than per-process, which rules out the obvious
// alternative: Envoy's connection id is a counter that restarts at zero in
// every gateway pod, and a marker signed on one pod verifies on any other, so
// two pods hand out colliding ids by construction.
func downstreamConnection() string {
	address, err := proxywasm.GetProperty([]string{"source", "address"})
	if err != nil {
		return ""
	}
	return string(address)
}

// currentRouteName reads Envoy's route_name property, empty when there is none
// (which no configured pattern should match).
func currentRouteName() string {
	name, err := proxywasm.GetProperty([]string{"route_name"})
	if err != nil {
		return ""
	}
	return string(name)
}

// matchesRoute reports whether this route is one the plugin owns.
//
// An empty list matches nothing on purpose: the failure mode of a missing
// config should be a plugin that does nothing, not one that starts
// authenticating traffic it was never pointed at.
func matchesRoute(patterns []*regexp.Regexp, routeName string) bool {
	if routeName == "" {
		return false
	}
	for _, pattern := range patterns {
		if pattern.MatchString(routeName) {
			return true
		}
	}
	return false
}

// localSkipConsumer decides whether this request can be allowed without asking
// the server, and what consumer to record if so.
//
// Three route policies qualify, and for the same reason: the server's answer
// is a constant function of things the gateway already holds, so the call is
// not redundant only while the server is down -- it is redundant always.
//
// On a **public** route the server evaluates no policy at all: scope,
// allowed_model_names and RBAC are skipped entirely, and even an unrecognised
// credential is let through. The answer depends on nothing but the identity.
//
// On an **authed** route it evaluates two things and no more, and both are
// facts about the key that the server publishes in the key's own entry -- see
// authedSkipEligible for why the third thing it looks like it evaluates, the
// user's RBAC against this model, is constant-true under this policy.
//
// On an **authed_mcp** route the same two facts decide, minus the model
// header: the route is selected by its path, not by a model name, so there is
// no header to require. The scope half is the key's own `mcp_unrestricted`
// bit rather than the inference bit -- see authedMcpSkipEligible.
//
// What stays on the server is `allowed_principals`, where the verdict turns on
// per-principal grants the gateway holds no copy of, and any key that is not
// flagged unrestricted, where it turns on a model list this config does not
// carry. Those are authorization proper, and they are asked afresh per request
// as before.
//
// The route policy is the whole control surface: there is deliberately no
// second toggle beside it, since a config that declared a route's policy and
// then declined to act on it would only be a way to carry a fact nobody reads.
// Whether a route gets the field at all is the reconciler's call, per route.
//
// The remaining limit is consumer fidelity, not safety. A `ref:` identity
// cannot be rendered locally because a custom key's consumer embeds its access
// key, which the `refs` table does not carry; guessing would corrupt the caller
// attribution in the access log, so those go to the server as usual. Sending
// them is never less strict -- the server would allow them too.
func localSkipConsumer(config PluginConfig, id identity, model string, now time.Time) (string, bool) {
	switch config.AccessPolicy {
	case accessPolicyPublic:
		// Nothing to establish: a public route asks nothing of the caller, so
		// naming one is the whole test. The empty body falls through to
		// localConsumer below -- Go does not fall into the next case.
	case accessPolicyAuthed:
		if !authedSkipEligible(config, id, model, now) {
			return "", false
		}
	case accessPolicyAuthedMcp:
		if !authedMcpSkipEligible(config, id, now) {
			return "", false
		}
	default:
		return "", false
	}
	return localConsumer(id)
}

// authedSkipEligible reports whether an authed route's authorization verdict is
// already settled by what the gateway holds.
//
// After authentication, /token-auth evaluates exactly two things on a
// non-public route (routes/token.py):
//
//	inference_scope(request, user)                        -- the key's scope
//	model_allowed_for_user(model_name, user.id, api_key)  -- model_name in
//	    accessible_model_names(user) ∩ allowed_model_names(key), the second
//	    term dropping out entirely when the key names no models
//
// `accessible_model_names` is what an authed policy settles. The
// `non_admin_user_models` view cross-joins every live non-admin principal with
// every route whose policy is PUBLIC or AUTHED, and an admin is handed every
// route unconditionally -- so on a route with this policy the set contains it
// for *every* caller, and the term is constant-true. It stays true for exactly
// the callers this plugin can name, too: the tables exclude SYSTEM principals
// and inactive or deleted ones, which is the same predicate the view carries.
//
// What is left is the key's own two restrictions, and the server publishes both
// as one flag in the key's entry -- a key is unrestricted when its scope admits
// inference and it names no model list. Folded into a single bit because the
// plugin has no use for the difference: either the key adds nothing to its
// user's reach, or the server has to be asked. The flag is re-derived on every
// reconcile pass and rides the same immediate flush as a revocation, so a key
// that gains a model list or loses inference scope stops qualifying on the same
// push that would have withdrawn it altogether.
//
// The model header is required even though nothing here compares it. The
// argument above substitutes "this route is authed" for the server's
// "model_name is accessible", and the two are the same question only because
// that header is what selected this route. Absent, the server answers 400 for
// an authenticated caller, and forwarding is how it keeps doing so.
//
// Anonymity is excluded rather than merely unreachable: an authed route has no
// anonymous callers to begin with, but "resolved, naming nobody" must never
// reach a path that treats it as an authenticated identity.
func authedSkipEligible(config PluginConfig, id identity, model string, now time.Time) bool {
	if id.State != identityResolved || id.Anonymous || model == "" {
		return false
	}
	return config.LocalAuth.unrestricted(id, now)
}

// authedMcpSkipEligible reports whether an authed MCP route's authorization
// verdict is already settled by what the gateway holds.
//
// The authed MCP policy is the authed policy without the model header
// requirement, and with its own scope bit. An MCP request carries no
// `x-higress-llm-model`: the route is selected by its unique
// `/mcp/<owner>/<slug>` path, so there is no header whose presence stands in
// for "the route was selected" and no model to bind the server's check to.
// Everything else is unchanged -- the key must be resolved, non-anonymous and
// mcp-unrestricted -- because on an authed MCP route the server's own check is
// likewise scope and key restriction only.
//
// The bit is `mcp_unrestricted`, not `unrestricted`: the two name different
// scopes, and an inference-only key is unrestricted on a model route while
// still needing the server's verdict here. A key whose entry carries only the
// older bit therefore costs an MCP route a round trip, which is the safe
// direction.
//
// Server lifecycle is deliberately not in this decision, because the gateway
// holds no copy of it: a disabled or deleted MCP server is the reconciler's to
// withdraw, in the same immediate flush as a revocation -- by removing the
// route's rule (or the route itself). Until that push lands the rule still
// declares the policy and still skips, exactly as a revoked key keeps
// authenticating until its own push lands; the window is bounded by the flush,
// not by this plugin. A rule dropped by the CR budget is the same absence as
// no rule: it costs the route a server round trip, never grants a skip.
//
// No marker is ever minted here: markerClaimsFor requires a model, and an MCP
// request carries none. That is sound only while MCP routes have no fallback
// that replaces Authorization -- the original credential survives to
// re-authenticate any redirect. Giving MCP such a fallback would need a
// model-independent marker identity first.
func authedMcpSkipEligible(config PluginConfig, id identity, now time.Time) bool {
	if id.State != identityResolved || id.Anonymous {
		return false
	}
	return config.LocalAuth.mcpUnrestricted(id, now)
}

// localConsumer renders the consumer for an identity the gateway named itself,
// empty when it cannot be known without asking the server.
func localConsumer(id identity) (string, bool) {
	if id.State != identityResolved {
		return "", false
	}
	// Nobody to name, and the server would not have named anyone either.
	if id.Anonymous {
		return anonymousConsumer, true
	}
	// A marker or a cache entry replays the consumer the server itself produced,
	// so it is exact by construction and works for both identity forms.
	if id.Consumer != "" {
		return id.Consumer, true
	}
	if id.AccessKey == "" || id.UserID <= 0 {
		return "", false
	}
	// Byte-identical to the server's own join. A generated key's access_key is
	// never absent, so the branch where the server omits that part cannot arise
	// here.
	return id.AccessKey + ".gpustack-" + strconv.FormatInt(id.UserID, 10), true
}

// skipAuthz allows the request locally, taking over the header rewrites that a
// 200 from the authorization service would otherwise have produced.
//
// Those rewrites are not incidental. Stripping `cookie` is what stops the
// client's own session cookie reaching the model -- on the authorized path that
// happens because /token-auth answers with a dummy value, so a skip that did not
// reproduce it would silently start forwarding a credential that never used to
// travel this far.
func skipAuthz(config PluginConfig, id identity, consumer, model, conn string, now time.Time) types.Action {
	// A skipped route makes no server call, so nothing else in the request path
	// logs anything: without this the plugin is indistinguishable from not being
	// in the chain at all. The always-on signal is X-Mse-Consumer reaching the
	// access log via ai-statistics; this line is for telling *which* tier
	// resolved the caller, and under which policy, when that needs diagnosing.
	log.Debugf("%s: allowing %s locally on a %s route, consumer %q",
		pluginName, describeCaller(id), config.AccessPolicy, consumer)
	applyUpstreamRewrites(config, consumer, id, now)
	// The server never runs on this path, so it can never mint the marker the
	// fallback pass needs. If the plugin cannot sign either, the redirect has
	// nothing to authenticate with.
	applyMarker(config, id, model, consumer, conn, now)
	return types.ActionContinue
}

// applyUpstreamRewrites finishes the request before it leaves for the model:
// stamp who is calling, then strip whatever must not travel further.
//
// The consumer header name is hard-coded rather than configurable, matching
// every other plugin in the ecosystem -- basic-auth, key-auth and jwt-auth write
// the literal, ai-statistics, ai-quota, ai-security-guard, cluster-key-rate-limit
// and ai-token-ratelimit all read a constant. Making it settable here would only
// allow a value nothing downstream reads, which would silently misattribute
// access logs and consumer-dimension rate limits rather than fail.
//
// Removal runs last so it also clears anything allowed_upstream_headers just
// copied in -- notably a `cookie: dummy=dummy` from a server that still sends
// one.
func applyUpstreamRewrites(config PluginConfig, consumer string, id identity, now time.Time) {
	if consumer != "" {
		_ = proxywasm.ReplaceHttpRequestHeader(headerConsumer, consumer)
	}
	// Written only when there is a value to write. The identity's own
	// priority, when it has one, replaces whatever is on the request. The
	// configured default does not: on the server-authorised path the
	// server's own header was relayed by applyUpstreamHeaders a moment
	// earlier, and it outranks the default -- so the request is read back
	// first. A client's copy is already gone (removed on the way in), so a
	// header present here is exactly the server's.
	_, relayed := proxywasm.GetHttpRequestHeader(headerRequestPriority)
	if priority, ok := requestPriority(config, id, now, relayed == nil); ok {
		_ = proxywasm.ReplaceHttpRequestHeader(headerRequestPriority, priority)
	}
	// The key id, from the table when the server did not already supply one.
	// The server's copy is relayed by applyUpstreamHeaders under the same
	// rule as the priority and outranks the table for the same reason: the
	// server is the authority, and on a path where it named the caller there
	// may be no entry here to read. A client's copy is already gone (removed
	// on the way in), so a header present here is exactly the server's.
	if _, err := proxywasm.GetHttpRequestHeader(headerAPIKeyID); err != nil {
		if keyID, ok := config.LocalAuth.apiKeyID(id, now); ok {
			_ = proxywasm.ReplaceHttpRequestHeader(headerAPIKeyID, strconv.FormatInt(keyID, 10))
		}
	}
	for _, name := range config.UpstreamRequest.HeadersToRemove {
		_ = proxywasm.RemoveHttpRequestHeader(name)
	}
}

// requestPriority renders the caller's inference request priority as the
// header value ai-proxy consumes, empty when there is none to publish.
//
// Two sources, in order. The caller's own priority, from whichever table
// entry answers for it. Then `request_priority_default`: the server's
// default priority class, written for every caller that has no class of
// its own -- an entry without a priority, a server response without the
// header, an anonymous caller on a public route. Resolving "this caller
// has no class, so it runs at the default" is this plugin's job, which is
// why the fallback lives here and not in ai-proxy: ai-proxy only translates
// p into each backend's dialect and does not know what a default is.
//
// `relayed` says the server already put its own priority header on the
// request. It outranks the default even when the two differ: the default is
// what to write when nobody said, not a correction of what the server said.
//
// Pure, so the lookup can be tested without a host. Nothing is written
// while local authentication is off: the fallback is switched off with the
// rest, so the kill switch still restores the old behaviour whole.
func requestPriority(config PluginConfig, id identity, now time.Time, relayed bool) (string, bool) {
	if !config.LocalAuth.Enabled {
		return "", false
	}
	if id.State == identityResolved && !id.Anonymous {
		if priority, ok := config.LocalAuth.priority(id, now); ok {
			return strconv.FormatInt(priority, 10), true
		}
	}
	if relayed {
		return "", false
	}
	if priority, ok := config.LocalAuth.priorityDefault(); ok {
		return strconv.FormatInt(priority, 10), true
	}
	return "", false
}

// resolveIdentity names the caller without leaving the gateway.
//
// Tier 0 is the marker, checked first because it is the only tier that can
// succeed on a fallback pass -- by then ai-proxy has replaced Authorization, so
// tier 1 necessarily misses. Tier 1 is a lookup in the local key table plus one
// fast hash.
//
// Everything that is not a confident match falls through to identityUnresolved
// rather than to a rejection. An expired entry, an unreadable digest, an access
// key the table has never heard of -- each of those is a statement about the
// gateway's copy of the world, not about the credential, and the server is the
// one that gets to be authoritative. The single exception is a known access key
// whose secret does not verify, which is a statement about the credential.
func resolveIdentity(config PluginConfig, requestHeaders [][2]string, conn string, now time.Time) identity {
	id := resolveIdentityTiers(config, requestHeaders, conn, now)
	if id.Source != sourceMarker && config.AuthCache.canSign() &&
		extractHeader(requestHeaders, config.AuthCache.Header) != "" {
		id.MarkerRejected = true
	}
	return id
}

func resolveIdentityTiers(config PluginConfig, requestHeaders [][2]string, conn string, now time.Time) identity {
	if !config.LocalAuth.Enabled {
		return identity{State: identityUnresolved}
	}
	marker, ok := resolveFromMarker(config, requestHeaders, conn, now)
	if ok {
		return marker
	}
	id := resolveBelowMarker(config, requestHeaders, now)
	// Carried onto whatever the lower tiers decided. When one of them names
	// the caller the flag is ignored; when none does it is what tells the
	// request path that the pass could have been resolved had the marker
	// still been live.
	id.MarkerExpired = marker.MarkerExpired
	return id
}

// resolveBelowMarker is every tier that reads a credential.
func resolveBelowMarker(config PluginConfig, requestHeaders [][2]string, now time.Time) identity {
	// Tiers 1 and 2 read the API key, and the server would not have. Its
	// authenticate_request is an if/elif chain -- basic, then cookie, then
	// bearer / x-api-key -- so whenever one of the first two is present the
	// bearer is never reached, and answering from it here would answer a
	// different question than the one being stood in for.
	//
	// Tier 0 above is exempt: a marker records a decision the server already
	// made, or a public-route skip, and the fallback pass that reads it is an
	// internal redirect of the very same request. Tier 3 is unreachable anyway,
	// since it requires that no credential at all be present.
	if hasServerFirstCredential(requestHeaders) {
		return identity{State: identityUnresolved}
	}
	if id, decided := resolveFromKeys(config, requestHeaders, now); decided {
		return id
	}
	if id, ok := resolveFromVerificationCache(config, requestHeaders, now); ok {
		return id
	}
	if id, ok := resolveAnonymous(config, requestHeaders); ok {
		return id
	}
	return identity{State: identityUnresolved}
}

// hasServerFirstCredential reports whether the request carries a credential the
// server would consult before the API key, making anything this plugin decides
// from that key a different answer than the server's.
//
// Three ways it diverges, all from the same cause, and all silent:
//
//   - a valid session cookie beside a mistyped bearer authenticates on the
//     server and would be rejected here;
//   - a valid session cookie beside a valid bearer authenticates *as the
//     session* there, so the consumer names the user rather than the key and
//     the key's scope and allowed_model_names do not apply -- while here the
//     key would be asserted, with both;
//   - an expired session cookie beside a valid bearer is a 401 on the server,
//     because the cookie branch is taken and returns nobody rather than falling
//     through, and would be allowed here.
//
// Only cookie and basic qualify. x-api-key sits in the same branch as the
// bearer, so tier 1 has already had its say about it.
func hasServerFirstCredential(requestHeaders [][2]string) bool {
	if extractHeader(requestHeaders, headerCookie) != "" {
		return true
	}
	authorization := extractHeader(requestHeaders, headerAuthorization)
	// Folded over the sliced prefix rather than the whole header: a bearer JWT
	// runs to kilobytes, and lower-casing one on every request would allocate a
	// copy of it to read six bytes.
	const basic = "basic "
	return len(authorization) >= len(basic) && strings.EqualFold(authorization[:len(basic)], basic)
}

// resolveFromKeys is tier 1: parse the credential, look the access key up, and
// check one fast hash. decided is false when this tier has nothing to say and
// the next one should run.
func resolveFromKeys(config PluginConfig, requestHeaders [][2]string, now time.Time) (id identity, decided bool) {
	if len(config.LocalAuth.Keys) == 0 {
		return identity{}, false
	}
	credential := extractCredential(requestHeaders)
	if credential == "" {
		return identity{}, false
	}
	accessKey, secretKey := parseAPIKey(credential)
	entry, found := config.LocalAuth.Keys[accessKey]
	if !found || entry.expired(now) {
		return identity{}, false
	}
	match, usable := verifySecretKeyDigest(entry.Digest, secretKey)
	if !usable {
		return identity{State: identityUnresolved, AccessKey: accessKey, DigestUnusable: true}, true
	}
	if !match {
		return identity{State: identityRejected}, true
	}
	return identity{State: identityResolved, Source: sourceKeys, AccessKey: accessKey, UserID: entry.UserID}, true
}

// resolveAnonymous recognises a request that carries no credential at all on a
// public route.
//
// This is the one case where "the server would have allowed it" is knowable
// without asking. The ambiguity that keeps other unresolved credentials going to
// the server is that /token-auth tries basic, then cookie, then bearer /
// x-api-key -- a bad bearer alongside a valid session cookie still
// authenticates, and the consumer would be a real identity rather than `none`.
// With none of them present there is nothing left for the server to succeed
// with, so its answer is fixed: allow, consumer `none`.
//
// It matters because anonymous access is the defining use of a public model, and
// without this it would be the one kind of public traffic that still needs a
// live server.
func resolveAnonymous(config PluginConfig, requestHeaders [][2]string) (identity, bool) {
	if config.AccessPolicy != accessPolicyPublic {
		return identity{}, false
	}
	for _, name := range credentialHeaders {
		if extractHeader(requestHeaders, name) != "" {
			return identity{}, false
		}
	}
	return identity{State: identityResolved, Source: sourceAnonymous, Anonymous: true}, true
}

// resolveFromMarker is tier 0: the identity this plugin (or the server) already
// established on an earlier pass of the same request.
//
// The model binding is what stops a marker being reused as a general bearer
// token. It holds on a fallback pass because a fallback route serves the same
// `x-higress-llm-model` and only swaps the upstream registry -- that invariant
// is load-bearing, so a mismatch is treated as no marker at all.
func resolveFromMarker(config PluginConfig, requestHeaders [][2]string, conn string, now time.Time) (identity, bool) {
	if !config.AuthCache.canSign() {
		return identity{}, false
	}
	raw := extractHeader(requestHeaders, config.AuthCache.Header)
	if raw == "" {
		return identity{}, false
	}
	signed, ours := decodeSignedMarker(config.AuthCache.SigningKey, raw, now)
	if !ours {
		return identity{}, false
	}
	// An expired marker of ours is reported as such, so the request path
	// can refuse the pass outright; anything else -- not ours, bad
	// signature, malformed -- stays an unnamed miss like a missing one.
	if signed.Expired {
		return identity{MarkerExpired: true}, false
	}
	claims := signed.Data
	if claims.Model == "" || claims.Model != extractHeader(requestHeaders, headerLLMModel) {
		return identity{}, false
	}
	// The marker is only meant to be read on the pass after the one that minted
	// it, and an internal redirect runs on the very same client connection.
	// Anyone else presenting the marker is on a connection of their own, so
	// requiring the two to match is what makes it useless away from the request
	// it belongs to.
	//
	// It has to be checked, because nothing strips a client-supplied copy of
	// this header and the marker travels on the upstream request: whoever
	// receives those requests -- a worker, an APM, a third-party provider --
	// gets a fresh bearer for the caller with every one. Binding it to the
	// connection is what stops that from being a standing ability to act as
	// them.
	//
	// Either side empty is a refusal rather than a match: a comparison between
	// two unreadable values would pass, which would turn the check into a
	// no-op precisely when the property is unavailable.
	if claims.Conn == "" || claims.Conn != conn {
		return identity{}, false
	}
	// An anonymous marker is only meaningful where anonymity is allowed. Without
	// this guard one minted on a public route could be replayed against a
	// non-public route serving the same model -- the model binding would hold --
	// and the plugin would report a resolved identity that names nobody.
	if claims.ID == identityAnonymousID {
		if config.AccessPolicy != accessPolicyPublic {
			return identity{}, false
		}
		return identity{
			State:     identityResolved,
			Source:    sourceMarker,
			Anonymous: true,
			Consumer:  claims.Consumer,
		}, true
	}

	// A server-minted marker carries no `id`, only a consumer. That is enough
	// for the server to answer with but not for the gateway to re-assert an
	// identity, so treat it as unresolved and let it be forwarded instead.
	accessKey, ref, ok := splitNormalizedID(claims.ID)
	if !ok {
		return identity{}, false
	}
	// Re-check the identity against the current tables. A marker is valid for
	// five minutes, so without this a key revoked and pushed out of `keys` would
	// keep working until its last marker expired -- and on a public route, where
	// nothing else calls the server, absence from `keys` is the *only* thing
	// revocation has to travel on. Falling through to unresolved rather than
	// rejecting keeps the usual rule: the server stays authoritative.
	if !identityStillValid(config, accessKey, ref, now) {
		return identity{}, false
	}
	return identity{
		State:     identityResolved,
		Source:    sourceMarker,
		AccessKey: accessKey,
		Ref:       ref,
		Consumer:  claims.Consumer,
	}, true
}

// identityStillValid confirms an identity obtained without a table lookup is
// still live: present in whichever table answers for its form, and not expired.
//
// This is what lets revocation work with no cache-invalidation step of its own.
// Nothing has to reach into a marker or a cache entry and delete it; removing
// the key from `keys` / `refs` is enough, because every identity that did not
// come from a lookup is checked against them before it is used. `refs` exists
// for exactly this: it cannot verify a credential, only confirm that an
// identity obtained some other way has not been withdrawn.
//
// An identity in neither table is not live here. That is the honest answer even
// when the tables are merely stale -- the caller falls through to the server,
// which is authoritative.
func identityStillValid(config PluginConfig, accessKey, ref string, now time.Time) bool {
	if accessKey != "" {
		entry, ok := config.LocalAuth.Keys[accessKey]
		return ok && !entry.expired(now)
	}
	entry, ok := config.LocalAuth.Refs[ref]
	return ok && !entry.expired(now)
}

// normalizedID renders the identity in the form the marker and the verification
// cache both index by. Empty when nothing was resolved.
func (i identity) normalizedID() string {
	switch {
	case i.Anonymous:
		return identityAnonymousID
	case i.AccessKey != "":
		return identityPrefixAccessKey + i.AccessKey
	case i.Ref != "":
		return identityPrefixRef + i.Ref
	}
	return ""
}

func dispatchAuthz(config PluginConfig, info requestInfo, requestHeaders [][2]string, id identity, conn string) types.Action {
	authzHeaders := buildAuthzRequestHeaders(config, info, requestHeaders, id, conn)
	model := extractHeader(requestHeaders, headerLLMModel)
	credential := extractCredential(requestHeaders)

	err := config.Authz.Client.Call(
		config.Authz.RequestMethod,
		config.Authz.Path,
		reconvertHeaders(authzHeaders),
		nil,
		func(statusCode int, responseHeaders http.Header, responseBody []byte) {
			if statusCode != http.StatusOK {
				// This callback is the one that paused the request, so it is
				// the one that owes the resume.
				if handleAuthzFailure(config, id, model, conn, statusCode, responseHeaders, responseBody) {
					proxywasm.ResumeHttpRequest()
				}
				return
			}
			applyUpstreamHeaders(config, responseHeaders)
			consumer := responseHeaders.Get(headerConsumer)
			// One clock for the rewrites and the marker below, for the same
			// reason the request phase holds a single `now`.
			now := time.Now()

			// The server has just named a caller this gateway could not. Take
			// the id it hands back so the request can mint a marker for its own
			// fallback pass, and remember it so the next request skips the
			// authentication half entirely. Done before the rewrites so the
			// identity they see is the final one.
			if id.State != identityResolved {
				if ref := responseHeaders.Get(headerKeyRef); ref != "" {
					id.Ref = ref
					storeVerification(config, credential, ref, consumer)
				}
			}

			applyUpstreamRewrites(config, consumer, id, now)

			applyMarker(config, id, model, consumer, conn, now)
			proxywasm.ResumeHttpRequest()
		},
		config.Authz.TimeoutMillis,
	)
	if err != nil {
		log.Errorf("%s: failed to dispatch authorization call: %v", pluginName, err)
		// A dispatch error and a 5xx from the server are the same event to the
		// failure-mode policy, so route both through it. What differs is the
		// resume: nothing was ever paused on this path, so resuming here would
		// be a resume against a request that is still iterating. Return an
		// action instead.
		if handleAuthzFailure(config, id, model, conn, http.StatusInternalServerError, nil, nil) {
			return types.ActionContinue
		}
		return types.ActionPause
	}
	return types.HeaderStopAllIterationAndWatermark
}

// buildAuthzRequestHeaders assembles the headers for the authorization call.
//
// Two shapes come out of here. With an unresolved identity the credential is
// forwarded and the server authenticates it, which is what happens today. With
// a resolved identity the plugin asserts the access key and strips every
// credential header, so the server can skip authentication and price only the
// policy evaluation.
//
// The stripping is the part that is easy to leave out and hard to notice: it is
// not enough to add the assertion header, because the credential would still be
// sitting there and the server would authenticate it anyway, quietly turning
// every request back into the shape the split was meant to avoid. Note also
// that upstream forwards Authorization unconditionally -- outside the
// allowed_headers matcher entirely -- so leaving it in place is the default
// behaviour rather than something a config has to ask for.
func buildAuthzRequestHeaders(config PluginConfig, info requestInfo, requestHeaders [][2]string, id identity, conn string) http.Header {
	authzHeaders := http.Header{}

	// Add, not Set: HTTP/2 lets a client split one logical Cookie across several
	// header fields, and collapsing them to the last one would hand the server a
	// fragment -- enough to fail cookie_auth on a session that is perfectly
	// valid. Every later step here deletes by name, so duplicates cannot survive
	// where a single authoritative value is meant.
	for _, header := range requestHeaders {
		if matchesHeader(config.Authz.AllowedHeaders, header[0]) {
			authzHeaders.Add(header[0], header[1])
		}
	}
	for key, value := range config.Authz.HeadersToAdd {
		authzHeaders.Set(key, value)
	}

	// The marker rides along without being declared in allowed_headers. It is
	// this plugin's own protocol with the server rather than a client header
	// the operator chose to expose, so requiring it in the CR would only create
	// a way to misconfigure it.
	if config.AuthCache.hasMarkerHeader() {
		if marker := extractHeader(requestHeaders, config.AuthCache.Header); marker != "" {
			authzHeaders.Set(config.AuthCache.Header, marker)
		}
	}

	// The connection this request is on, for the server to bind its marker to.
	// Set unconditionally, and with Set so any client-supplied copy is
	// overwritten: the whole guarantee is that this value names the connection
	// the client is actually on, not one it asked to be. An empty conn (no
	// source.address) is sent as empty, which the server treats as unbindable
	// and refuses to short-circuit on -- the same posture the plugin takes for
	// its own marker when the address is missing.
	authzHeaders.Set(headerDownstreamConn, conn)

	// The matched Envoy route_name this request is pinned to, raw (including
	// any namespace prefix), so the server can resolve the target resource with
	// the same key the gateway uses. Dropped first so a client-supplied copy
	// can never survive through a wide allowed_headers matcher when the route
	// name is empty, and set with Set to overwrite any client copy when
	// non-empty. Lives only on the authorization call.
	authzHeaders.Del(headerRouteName)
	if info.RouteName != "" {
		authzHeaders.Set(headerRouteName, info.RouteName)
	}

	// Never relay a client-supplied assertion. The transformer plugin strips
	// both at priority 810 before this plugin runs at 360, so reaching this
	// line with one present should be impossible -- which is exactly why it is
	// worth two lines to guarantee, since the failure mode is a client naming
	// any identity it likes.
	authzHeaders.Del(headerAccessKey)
	authzHeaders.Del(headerKeyRef)
	// The consumer travels the other way -- the server produces it, never reads
	// it -- so a copy here could only have come from the client. The request
	// phase already removes it, but repeating it keeps this function correct
	// independent of the order its caller does things in.
	authzHeaders.Del(headerConsumer)
	// The priority travels the same way -- the server produces it, never
	// reads it -- so a copy on the authorization call could only be the
	// client's, and the request phase already removed it.
	authzHeaders.Del(headerRequestPriority)
	// So does the key id.
	authzHeaders.Del(headerAPIKeyID)

	// Anonymity is not an identity to assert: telling the server authentication
	// is done while naming nobody would have it skip the check and evaluate
	// policy for a caller that does not exist. Unreachable today -- an anonymous
	// identity always takes the local-allow path -- but the failure would be
	// severe enough to be worth closing here too.
	if id.State == identityResolved && !id.Anonymous {
		for _, name := range credentialHeaders {
			authzHeaders.Del(name)
		}
		if id.AccessKey != "" {
			authzHeaders.Set(headerAccessKey, id.AccessKey)
		}
		if id.Ref != "" {
			authzHeaders.Set(headerKeyRef, id.Ref)
		}
	} else if authorization := extractHeader(requestHeaders, headerAuthorization); authorization != "" {
		authzHeaders.Set(headerAuthorization, authorization)
	}

	authzHeaders.Set(headerOriginalMethod, info.Method)
	authzHeaders.Set(headerOriginalURI, info.Path)
	authzHeaders.Set(headerXForwardedProto, info.Scheme)
	authzHeaders.Set(headerXForwardedMethod, info.Method)
	authzHeaders.Set(headerXForwardedURI, info.Path)
	authzHeaders.Set(headerXForwardedHost, info.Host)

	return authzHeaders
}

// applyUpstreamHeaders copies the authorized response's headers onto the
// request heading for the model.
func applyUpstreamHeaders(config PluginConfig, responseHeaders http.Header) {
	for name, values := range responseHeaders {
		if len(values) == 0 {
			continue
		}
		if relayUpstreamHeader(config, name, values[0]) {
			_ = proxywasm.ReplaceHttpRequestHeader(name, values[0])
		}
	}
}

// relayUpstreamHeader is relayResponseHeader with the value in hand. The two
// headers that travel without being declared are held to the contract of
// their table counterpart, so a malformed value is dropped here rather than
// handed on: a bad priority would reach ai-proxy, which would have to treat
// it as 0 anyway, and a bad key id would reach token-usage, which would
// report it. Neither is worth a client-visible error.
func relayUpstreamHeader(config PluginConfig, name, value string) bool {
	if !relayResponseHeader(config, name) {
		return false
	}
	if strings.EqualFold(name, headerRequestPriority) {
		_, ok := parseRequestPriority(value)
		return ok
	}
	if strings.EqualFold(name, headerAPIKeyID) {
		_, ok := parseAPIKeyID(value)
		return ok
	}
	return true
}

// isAuthzOnlyHeader reports whether a header belongs exclusively to the
// plugin-to-/token-auth protocol and must never be relayed from an
// authorization response onto the upstream request, regardless of
// allowed_upstream_headers.
func isAuthzOnlyHeader(name string) bool {
	return strings.EqualFold(name, headerRouteName) ||
		strings.EqualFold(name, headerDownstreamConn) ||
		strings.EqualFold(name, headerAccessKey) ||
		strings.EqualFold(name, headerKeyRef)
}

// relayResponseHeader decides whether a header from the authorization
// response continues to the upstream request.
//
// Internal plugin-to-/token-auth headers (route name, downstream connection,
// access key and key ref) are always excluded regardless of
// allowed_upstream_headers so a permissive matcher cannot leak them upstream.
//
// Besides the operator's matcher, three headers travel unconditionally
// because they have one fixed meaning this plugin owns: the marker (see
// isMarkerHeader), the request priority and the key id. For the latter two
// the server is the only source when the identity was its to name -- a
// credential this plugin cannot verify has no table entry to read a value
// from -- so requiring either in allowed_upstream_headers would only create
// a way to lose it.
func relayResponseHeader(config PluginConfig, name string) bool {
	if isAuthzOnlyHeader(name) {
		return false
	}
	return matchesHeader(config.Authz.AllowedUpstreamHeaders, name) ||
		isMarkerHeader(config, name) ||
		strings.EqualFold(name, headerRequestPriority) ||
		strings.EqualFold(name, headerAPIKeyID)
}

// applyMarker replaces the marker on the upstream request with one this plugin
// signed, so the fallback pass can re-establish the identity locally instead of
// depending on the server being reachable.
//
// Overwriting rather than appending is the point: the server's own marker
// carries a consumer but no identity, which the gateway cannot act on.
// warnedMissingConnection keeps the warning in applyMarker to one line per VM.
var warnedMissingConnection bool

func applyMarker(config PluginConfig, id identity, model, consumer, conn string, now time.Time) {
	claims, ok := markerClaimsFor(config, id, model, consumer, conn)
	if !ok {
		// One non-mint is worth reporting: an unreadable downstream address
		// disables markers entirely, and the cost lands on the pass this
		// plugin exists to serve -- a redirect on a public route has no server
		// to fall back to. Every other reason here is a deliberate non-mint.
		//
		// Once per VM. Per-worker duplication is acceptable; a line per request
		// is not.
		if conn == "" && !warnedMissingConnection {
			warnedMissingConnection = true
			log.Warnf("%s: no downstream address available, so auth markers are "+
				"disabled and a fallback pass has to ask the server", pluginName)
		}
		return
	}
	token, err := signMarker(config.AuthCache.SigningKey, claims, now.Add(markerTTL))
	if err != nil {
		log.Errorf("%s: failed to sign auth marker: %v", pluginName, err)
		return
	}
	_ = proxywasm.ReplaceHttpRequestHeader(config.AuthCache.Header, token)
}

// markerClaimsFor decides whether this request can carry a plugin-minted marker
// and what goes in it.
//
// All three claims are required. Without an identity the fallback pass would
// get a consumer it cannot act on -- worse than nothing, because replacing the
// server's marker with one the server cannot read would break the very pass the
// marker exists for. So when anything is missing, leave the server's marker
// alone and let the existing path handle it.
func markerClaimsFor(config PluginConfig, id identity, model, consumer, conn string) (markerClaims, bool) {
	if !config.LocalAuth.Enabled || !config.AuthCache.canSign() {
		return markerClaims{}, false
	}
	normalized := id.normalizedID()
	if normalized == "" || model == "" || consumer == "" {
		return markerClaims{}, false
	}
	// No marker at all rather than one bound to nothing: an empty value would
	// be refused on the way back in, so minting it would only cost a signature
	// and leave a bearer lying on the upstream request that no pass can use.
	// The redirect then falls back to asking the server, which is a degradation
	// and not a hole.
	//
	// The warning for it lives in applyMarker, which keeps this a pure function
	// the tests can call without a host.
	if conn == "" {
		return markerClaims{}, false
	}
	return markerClaims{ID: normalized, Consumer: consumer, Model: model, Conn: conn}, true
}

// describeCaller renders an identity for a log line, never including a
// credential -- an access key is already public in the consumer string, a secret
// never is.
func describeCaller(id identity) string {
	if normalized := id.normalizedID(); normalized != "" {
		return normalized + " (via " + id.Source.String() + ")"
	}
	return "an unresolved caller"
}

// describeForm names which shape the authorization call will take, which is the
// single most useful thing to know when local authentication is misbehaving.
func describeForm(id identity) string {
	if id.State == identityResolved {
		return "asserting the identity"
	}
	return "forwarding the credential"
}

// isMarkerHeader mirrors the unconditional forwarding done on the request side,
// so the marker survives to the upstream request and therefore through an
// internal redirect.
func isMarkerHeader(config PluginConfig, name string) bool {
	return config.AuthCache.hasMarkerHeader() && http.CanonicalHeaderKey(name) == http.CanonicalHeaderKey(config.AuthCache.Header)
}

// failureModeAllows reports whether the failure-mode policy lets a failed
// authorization through.
//
// Only the service's own failures qualify. A 401 or 403 is a real verdict and is
// never waived; 5xx is the only signal available for "no verdict came back",
// since Envoy synthesises 503 when it cannot connect and a timeout surfaces as
// 502, with nothing in the callback to tell either from a genuine upstream 5xx.
//
// Two widths, both off by default so the shipped behaviour stays fail closed:
// the authenticated form allows callers the plugin named itself, which keeps an
// outage from interrupting legitimate traffic; the blanket form allows everyone,
// including requests carrying no credential at all.
//
// An authed_mcp route is the exception: it never fails open, whatever the
// flags say. A tool call can act with the caller's authority on data the
// gateway cannot see, and the server is the only holder of the provider and
// tool policy, so an outage must refuse the call rather than guess. Model
// inference keeps the availability trade the flags describe.
func failureModeAllows(config PluginConfig, id identity, statusCode int) bool {
	if statusCode < http.StatusInternalServerError {
		return false
	}
	if config.AccessPolicy == accessPolicyAuthedMcp {
		return false
	}
	if config.FailureModeAllow {
		return true
	}
	// Anonymous is a resolved identity that names nobody, so it must not count
	// as authenticated here. It only ever arises on public routes, which never
	// reach this call, but the two concepts are worth keeping apart.
	return config.FailureModeAllowAuthenticated &&
		id.State == identityResolved && !id.Anonymous
}

// statusForFailure maps an authorization failure onto the status the client
// sees. The service's own failures are reported as status_on_error rather than
// leaked as a 5xx; a real verdict is relayed unchanged.
func statusForFailure(config PluginConfig, statusCode int) uint32 {
	if statusCode >= http.StatusInternalServerError {
		return config.StatusOnError
	}
	return uint32(statusCode)
}

// handleAuthzFailure applies the failure-mode policy to a non-200 result,
// sending the client response when the verdict is to reject.
//
// It reports whether the request may proceed but deliberately does not resume
// it: only the async callback ever paused the request, so only the async
// callback may resume, and folding that decision in here would mean resuming a
// request that is still iterating on the synchronous dispatch-error path.
func handleAuthzFailure(config PluginConfig, id identity, model, conn string, statusCode int,
	responseHeaders http.Header, responseBody []byte) (allowed bool) {
	if failureModeAllows(config, id, statusCode) {
		// Letting a request through means finishing it like any other allowing
		// path, not just returning true. Skipping this would send the client's
		// own cookie to the model -- and through ai-proxy to a third-party
		// provider -- which is the one thing headers_to_remove exists to
		// prevent, and it would leave the consumer unset in the access log.
		consumer, _ := localConsumer(id)
		now := time.Now()
		applyUpstreamRewrites(config, consumer, id, now)
		// Same rule as everywhere else: no server 200, so the plugin owes the
		// marker. Without it the redirect pass of this very request would fail
		// to name the caller and be rejected -- during the outage the marker is
		// there to survive.
		applyMarker(config, id, model, consumer, conn, now)

		// Worth a line: it only fires while the authorization service is down,
		// and it is the one outcome where a request was served without a
		// verdict. Upstream signals this by adding a header to the upstream
		// request instead, which here would travel to a model worker that does
		// not read it -- and, through ai-proxy, to a third-party provider.
		log.Warnf("%s: authorization service failed (%d); allowing %s without a verdict",
			pluginName, statusCode, describeCaller(id))
		return true
	}

	clientHeaders := responseHeaders
	if config.Authz.AllowedClientHeaders != nil {
		clientHeaders = http.Header{}
		for name, values := range responseHeaders {
			if len(values) > 0 && matchesHeader(config.Authz.AllowedClientHeaders, name) {
				clientHeaders.Set(name, values[0])
			}
		}
	}

	body := responseBody
	if len(body) == 0 {
		body = nonEmptyRejectionBody
	}
	_ = sendResponse(statusForFailure(config, statusCode), detailUnauthorized, clientHeaders, body)
	return false
}
