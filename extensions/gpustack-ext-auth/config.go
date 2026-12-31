package main

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
)

const (
	defaultStatusOnError = http.StatusForbidden
	defaultTimeoutMillis = 1000
	defaultServicePort   = 80

	// endpointModeForwardAuth is the only supported mode, so the field never
	// needs to be written. Upstream ext-auth also offers `envoy` mode (proxy
	// the original method and path under a prefix); GPUStack has only ever used
	// forward_auth against /token-auth, and carrying the other mode would mean
	// carrying a second request-shaping path that nothing exercises.
	//
	// An explicit `envoy` is rejected rather than ignored. Ignoring it would
	// let a config copied from upstream shape requests as forward_auth without
	// saying so, pointing authorization calls at the wrong endpoint -- under
	// FAIL_OPEN that degrades to unauthenticated traffic rather than an error.
	endpointModeForwardAuth = "forward_auth"
)

// PluginConfig is the merged view a request sees: the global block from
// defaultConfig with the matched rule's fields laid over it.
type PluginConfig struct {
	// RouteMatchRegexes is the safety gate: the plugin acts on a request only
	// when Envoy's `route_name` matches one of these.
	//
	// It has to be a plugin-level check rather than a rule, because the SDK's
	// matcher falls back to the global config when nothing matches
	// (RuleMatcher.GetMatchConfig) -- so "no rule matched" cannot by itself mean
	// "not ours". Anything in defaultConfig otherwise reaches every route on the
	// gateway, including other tenants sharing it.
	//
	// Empty matches nothing, which makes an unconfigured plugin inert rather
	// than one that starts authorizing traffic it was never meant to see.
	// Patterns are not anchored implicitly; write `^` if that is what is meant.
	RouteMatchRegexes []*regexp.Regexp

	// AccessPolicy is the route's own policy as declared by its matched rule
	// (the per-route matchRules mode). Absent when no rule matched or the rule
	// declared none, which is what makes a missing rule fail towards
	// "authorize normally" -- and equally what makes a policy this build does
	// not recognise do the same. A rule dropped by the CR budget is the same
	// absence: it costs a round trip, never grants a skip.
	//
	// Absent also leaves room for the flattened mode below: effectiveAccessPolicy
	// then resolves a policy from the id lists and the route name. An explicit
	// rule policy always wins over the lists, so the two modes coexist.
	//
	// A rule is the only place access_policy can be declared; parseGlobalConfig
	// drops it from the global block.
	AccessPolicy string

	// AccessPolicyInGlobalBlock records that defaultConfig declared an
	// access_policy and it was dropped. Reported rather than logged where it
	// is found, for the same reason as identity.DigestUnusable: wasm-go's
	// logger is a host call and panics without a proxy-wasm host, so a log
	// line in the parser would put it out of reach of every unit test that
	// parses a config.
	AccessPolicyInGlobalBlock bool

	// The flattened route-policy lists: the compact alternative to one
	// matchRule per route. Each is a positive whitelist of bare route/server
	// ids -- presence grants the named policy, absence asks the server -- so a
	// CR truncated by budget loses skips, never grants them, exactly like the
	// key table. An id costs ~8 bytes against a rule's ~170, which is what
	// makes the family's CR cost flat in its member count.
	//
	// The plugin recovers the id from the route name (routePolicyFromLists)
	// and resolves a policy only when the matched rule carries no access_policy
	// of its own. The reconciler renders these inside `_rules_` entries
	// selected by `_match_route_prefix_` (one per route family), so a request
	// sees only its own family's lists; they parse wherever they appear,
	// global or rule, like every other field.
	PublicRoutes     map[string]struct{} // model route ids -> public
	AuthedRoutes     map[string]struct{} // model route ids -> authed
	AuthedMcpServers map[string]struct{} // MCP server ids -> authed_mcp
	PublicMcpServers map[string]struct{} // MCP server ids -> public

	// DelegatedMcpServers names the MCP servers whose route is a delegated
	// pass-through: the built-in helper, which authenticates and authorizes the
	// caller itself. Nothing is stripped on such a route (resolveHeadersToRemove),
	// so the caller's cookie and x-api-key reach the server that re-checks them.
	// It is a policy list like the four above, not a route matcher, and the
	// reconciler renders it in a `_rules_` entry of its own -- which is why
	// parseGlobalConfig lifts it out of `_rules_` into the block every rule
	// inherits (liftDelegatedMcpServers).
	DelegatedMcpServers map[string]struct{} // MCP server ids -> delegated

	LocalAuth       LocalAuth
	Authz           Authz
	AuthCache       AuthCache
	UpstreamRequest UpstreamRequest

	// StatusOnError is the status used when the authorization service is
	// unreachable or answers 5xx. Top-level rather than nested under Authz,
	// matching upstream's ExtAuthConfig.StatusOnError.
	StatusOnError uint32

	// FailureModeAllow lets **any** request through when the authorization
	// service fails, authenticated or not. Defaults to false, i.e. fail closed --
	// the behaviour GPUStack has today, since it has never set the upstream flag
	// either. On an internet-facing gateway this turns an outage into an open
	// inference proxy, so prefer FailureModeAllowAuthenticated unless that is
	// genuinely what is wanted. Neither flag applies to an authed_mcp route,
	// which always fails closed.
	FailureModeAllow bool

	// FailureModeAllowAuthenticated is the narrow form: allow the request only
	// when the plugin resolved the caller locally. It keeps a server outage from
	// interrupting legitimate traffic without opening the models to anyone who
	// asks, which is the distinction blanket fail-open cannot make.
	//
	// Authorization is still skipped for the duration, so a key valid for one
	// model can reach another until the server returns.
	//
	// An authed_mcp route ignores it: the server holds the provider and tool
	// policy, so an outage refuses the call instead of skipping that check.
	FailureModeAllowAuthenticated bool
}

// The ingress-name shapes gpustack renders (gateway/utils.py): a model route
// is `ai-route-route-<id>.internal` with a `.fallback.internal` sibling, an
// MCP server is `mcp-server-<id>` with no fallback. The flattened lists carry
// bare ids, so the plugin recovers the id by stripping these affixes. This is
// a naming contract with the reconciler; the fallback suffix is stripped
// before the plain one so `.fallback.internal` is not read as `.internal`.
const (
	modelRouteIngressPrefix  = "ai-route-route-"
	mcpServerIngressPrefix   = "mcp-server-"
	modelRouteFallbackSuffix = ".fallback.internal"
	modelRouteSuffix         = ".internal"
)

// effectiveAccessPolicy is the policy a request runs under: the matched
// rule's own access_policy first (the per-route matchRules mode), then the
// flattened id lists resolved against the route name, then none. The
// precedence is what keeps the old mode working unchanged alongside the new.
func effectiveAccessPolicy(config PluginConfig, routeName string) string {
	if config.AccessPolicy != "" {
		return config.AccessPolicy
	}
	return routePolicyFromLists(config, routeName)
}

// resolveAccessPolicy is the policy a request runs under. Nothing is inferred
// from the request path: the hub's ingress name yields the pseudo id the
// reconciler lists in `authed_mcp_servers`, exactly like a provider's id.
func resolveAccessPolicy(config PluginConfig, routeName string) string {
	return effectiveAccessPolicy(config, routeName)
}

// routePolicyFromLists resolves a policy from the flattened id lists. The
// route name selects the family and yields the id; a listed id grants its
// policy, an unlisted one (or a name of neither family) yields none, so the
// request authorizes at the server. Both lookups are positive: nothing here
// grants a skip on absence.
//
// An id in both of a family's lists is a conflict, not a precedence question:
// it can arise when a rule redeclares one list while inheriting the other, and
// granting the less restrictive member (public) would locally allow an
// anonymous request on a route also declared authed. A conflict therefore
// yields no policy in both families, leaving the server authoritative -- the
// one direction that never widens access.
func routePolicyFromLists(config PluginConfig, routeName string) string {
	name := routeLeaf(routeName)
	switch {
	case strings.HasPrefix(name, modelRouteIngressPrefix):
		id := strings.TrimPrefix(name, modelRouteIngressPrefix)
		id = strings.TrimSuffix(id, modelRouteFallbackSuffix)
		id = strings.TrimSuffix(id, modelRouteSuffix)
		_, public := config.PublicRoutes[id]
		_, authed := config.AuthedRoutes[id]
		switch {
		case public && authed:
			return ""
		case public:
			return accessPolicyPublic
		case authed:
			return accessPolicyAuthed
		}
	case strings.HasPrefix(name, mcpServerIngressPrefix):
		id := strings.TrimPrefix(name, mcpServerIngressPrefix)
		_, authed := config.AuthedMcpServers[id]
		_, public := config.PublicMcpServers[id]
		switch {
		case public && authed:
			return ""
		case authed:
			return accessPolicyAuthedMcp
		case public:
			return accessPolicyPublic
		}
	}
	return ""
}

// routeLeaf strips the namespace prefix Higress puts on a route name when the
// ingress lives outside the gateway's own namespace.
func routeLeaf(routeName string) string {
	if i := strings.LastIndex(routeName, "/"); i >= 0 {
		return routeName[i+1:]
	}
	return routeName
}

// mcpServerIDFromRouteName recovers the server id from an MCP server ingress
// name, `mcp-server-<id>` under an optional namespace -- the same id the
// flattened lists carry, and the hub's `hub-mcp` among them. ok is false for
// any other route name, or an empty id.
func mcpServerIDFromRouteName(routeName string) (string, bool) {
	id, ok := strings.CutPrefix(routeLeaf(routeName), mcpServerIngressPrefix)
	if !ok || id == "" {
		return "", false
	}
	return id, true
}

// resolveHeadersToRemove is the list stripped from the request heading for
// the upstream on this route: the matched rule's list, except on a delegated
// MCP server's route, where nothing is stripped. The server behind a
// delegated route authorizes the caller itself, so the caller's cookie and
// x-api-key have to survive the gateway for it to re-authenticate them.
//
// Keyed on the route's id rather than on which `_rules_` entry matched: the
// delegated entry shares the MCP route prefix with the policy entry before
// it, and the SDK hands a request the first match, so a delegated route may
// be served under either entry's config. A model route, and an MCP server
// that is not listed, keep the configured list.
func resolveHeadersToRemove(config PluginConfig, routeName string) []string {
	if id, ok := mcpServerIDFromRouteName(routeName); ok {
		if _, delegated := config.DelegatedMcpServers[id]; delegated {
			return nil
		}
	}
	return config.UpstreamRequest.HeadersToRemove
}

// LocalAuth holds the authentication state pushed down to the gateway.
//
// Its two tables are disjoint and serve different jobs. Keys is indexed by
// access_key and both authenticates a credential and answers revocation and
// expiry. Refs is indexed by api_keys.id and is a validity index only -- it
// cannot verify a credential, only confirm that an identity obtained elsewhere
// is still live. Which table a key lands in is decided by a single predicate on
// the server: it has a digest, or it does not.
type LocalAuth struct {
	Enabled bool
	Keys    map[string]keyEntry
	Refs    map[string]refEntry

	// RequestPriorityDefault is the numeric value of the server's default
	// request-priority class: what a caller that has no class of its own
	// runs at. Nil means "not configured", and then nothing changes -- a
	// request that would not have carried a priority header still does not.
	//
	// A number rather than the class name: a name would need this plugin to
	// hold the whole class table to resolve it, and that table travels in the
	// same CR and on the same reconcile tick, so the delay would be identical
	// for one more table and one more lookup.
	RequestPriorityDefault *int64

	// RequestPriorityDefaultInvalid records that `request_priority_default`
	// was declared and could not be read as a priority. Reported rather than
	// logged where it is found, for the same reason as
	// identity.DigestUnusable: see PluginConfig.AccessPolicyInGlobalBlock.
	// The value is treated as not set, like every other unreadable config
	// value here -- a config mistake must not fail requests.
	RequestPriorityDefaultInvalid bool
}

// priorityDefault reports the configured default priority, if there is one.
// Read on every request from the live config rather than carried on a
// marker, so a change to the default applies on the push that carries it
// and never waits for a marker to expire.
func (l LocalAuth) priorityDefault() (int64, bool) {
	if l.RequestPriorityDefault == nil {
		return 0, false
	}
	return *l.RequestPriorityDefault, true
}

// unrestricted reports whether the key behind this identity is still live and
// adds no restriction of its own to what its user may reach.
//
// A fresh lookup rather than a bit carried on the identity, for two reasons.
// Tiers 0 and 2 name a caller without ever reading its entry -- a marker and a
// cache entry both answer from what the server said earlier -- so reading the
// flag here is the only place it can be read at all. And reading it from the
// live table on every request is the same property that lets revocation work
// with no invalidation step: an entry withdrawn or narrowed between two
// requests stops qualifying on the next one.
//
// Expiry is re-checked for the same reason. The tier that named the caller has
// already done it, but this function is what a reader has to trust on its own,
// and the cost is a map lookup that already happened.
func (l LocalAuth) unrestricted(id identity, now time.Time) bool {
	if id.AccessKey != "" {
		entry, ok := l.Keys[id.AccessKey]
		return ok && !entry.expired(now) && entry.Unrestricted
	}
	if id.Ref == "" {
		return false
	}
	entry, ok := l.Refs[id.Ref]
	return ok && !entry.expired(now) && entry.Unrestricted
}

// mcpUnrestricted reports whether the key behind this identity is still live
// and adds no restriction to what its user may reach over MCP.
//
// Deliberately not `unrestricted`: that bit is the inference scope. A key
// whose scope is inference-only is unrestricted on a model route and still
// has to be asked about on an MCP route, so reading the old bit here would
// let it bypass the new mcp scope. Absent still means "ask the server".
func (l LocalAuth) mcpUnrestricted(id identity, now time.Time) bool {
	if id.AccessKey != "" {
		entry, ok := l.Keys[id.AccessKey]
		return ok && !entry.expired(now) && entry.McpUnrestricted
	}
	if id.Ref == "" {
		return false
	}
	entry, ok := l.Refs[id.Ref]
	return ok && !entry.expired(now) && entry.McpUnrestricted
}

// priority reports the inference request priority configured for the key
// behind this identity, if the key is still live and carries one.
//
// A fresh table lookup for the same reasons as unrestricted, and one more:
// on the server-authorised path the identity may only have been named by the
// server a moment ago, so there was no entry to carry a value from. Anonymous
// and unresolved identities have no key and therefore no priority of their
// own; whether the request then carries the configured default is
// requestPriority's decision, not the table's.
func (l LocalAuth) priority(id identity, now time.Time) (int64, bool) {
	var p *int64
	switch {
	case id.AccessKey != "":
		entry, ok := l.Keys[id.AccessKey]
		if !ok || entry.expired(now) {
			return 0, false
		}
		p = entry.Priority
	case id.Ref != "":
		entry, ok := l.Refs[id.Ref]
		if !ok || entry.expired(now) {
			return 0, false
		}
		p = entry.Priority
	default:
		return 0, false
	}
	if p == nil {
		return 0, false
	}
	return *p, true
}

// apiKeyID reports the row id of the key behind this identity, if the key is
// still live and its entry carries one.
//
// A fresh table lookup for the same reasons as priority: a marker or a cache
// hit names the caller without ever reading its entry, and an id corrected
// on the server should reach the next report, not the next marker expiry.
// Anonymous and unresolved identities have no key, so they have no id.
func (l LocalAuth) apiKeyID(id identity, now time.Time) (int64, bool) {
	var p *int64
	switch {
	case id.AccessKey != "":
		entry, ok := l.Keys[id.AccessKey]
		if !ok || entry.expired(now) {
			return 0, false
		}
		p = entry.ID
	case id.Ref != "":
		entry, ok := l.Refs[id.Ref]
		if !ok || entry.expired(now) {
			return 0, false
		}
		p = entry.ID
	default:
		return 0, false
	}
	if p == nil {
		return 0, false
	}
	return *p, true
}

// Authz is the authorization call: endpoint, and which headers cross it in
// each direction. Structurally upstream's `http_service`.
type Authz struct {
	Client        wrapper.HttpClient
	RequestMethod string
	Path          string
	TimeoutMillis uint32

	AllowedHeaders         matcher
	HeadersToAdd           map[string]string
	AllowedUpstreamHeaders matcher
	AllowedClientHeaders   matcher
}

// UpstreamRequest holds rewrites applied to the request heading for the model.
//
// Separate from Authz because they apply whether or not an authorization call
// happened: on a public route no call is made, so nothing under
// `authorization_response` is reachable, yet the request still has to be
// scrubbed before it leaves.
type UpstreamRequest struct {
	// HeadersToRemove are stripped from the upstream request, lower-cased.
	//
	// On the request path this is the list resolveHeadersToRemove picked for the
	// route: nothing at all on a delegated MCP server's route, the configured
	// list everywhere else.
	//
	// This replaces the `cookie: dummy=dummy` trick. ext-auth can only *set*
	// response headers, never delete them, so the server overwrote the client's
	// cookie with a junk value to keep a session credential from reaching the
	// model. A wasm plugin can remove the header outright, which achieves the
	// same thing without a magic constant shared across two codebases and
	// without handing the model a nonsense cookie.
	HeadersToRemove []string
}

// AuthCache names the header carrying the signed "already authenticated"
// marker, and holds the key used to sign and check it. The marker is how a
// request survives an internal redirect: on the fallback pass ai-proxy has
// already replaced Authorization with the provider credential, so no
// credential-based check can succeed and only the marker can re-establish who
// the caller is.
type AuthCache struct {
	Header string

	// SigningKey is the HMAC key, used as the literal bytes of the configured
	// string -- the hex is NOT decoded first. That matches PyJWT, which encodes
	// a str key as UTF-8, so a value derived server-side with
	// `hmac(jwt_secret_key, b"gateway-auth-cache").hexdigest()` interoperates.
	// Decoding it here would produce a different key and reject every marker,
	// silently: the same trap as the digest salt in credential.go.
	//
	// Absent is a supported state. The plugin then leaves markers strictly
	// alone -- forwarding and relaying whatever the server minted -- rather
	// than replacing them with ones the server cannot read.
	SigningKey []byte
}

// hasMarkerHeader reports whether a marker header name is configured.
func (a AuthCache) hasMarkerHeader() bool { return a.Header != "" }

// canSign reports whether the plugin may mint and check its own markers.
func (a AuthCache) canSign() bool { return a.Header != "" && len(a.SigningKey) > 0 }

// parseGlobalConfig reads the defaultConfig block.
//
// Every field is optional here. The global block legitimately carries only
// shared state (keys, endpoint, timeouts) while the decision to act at all
// lives in the rules, so an incomplete global config is normal rather than an
// error -- rejecting it would leave the matcher with a zero-value global and
// silently disable the plugin on every route.
func parseGlobalConfig(raw gjson.Result, config *PluginConfig) error {
	if err := parseInto(raw, config); err != nil {
		return err
	}
	// The SDK hands this function the whole defaultConfig, `_rules_` included.
	// The delegated ids live only there, so they are lifted into the block
	// every rule inherits; see liftDelegatedMcpServers.
	liftDelegatedMcpServers(raw.Get(rulesKey), config)
	// A policy names one route, so the global block is the one place it cannot
	// mean anything: every rule inherits what is here, and `public` would then
	// skip authorization on every route the gate claims. Dropping it is what
	// makes the README's rule-only contract hold by construction rather than by
	// the reconciler remembering.
	//
	// Dropped rather than rejected, because rejecting is not available at this
	// layer. wasm-go's rule matcher records a global parse error and carries on
	// whenever any rule parses at all, leaving every rule to be parsed against
	// a *zero-valued* global (matcher/rule_matcher.go, the `len(rules) == 0`
	// branch is the only one that surfaces the error). For this plugin a zero
	// global is an empty route gate -- the plugin then matches no route, which
	// means declining to authenticate anything and letting the gateway serve
	// every request unauthenticated. An error here would answer a
	// misconfiguration that widens the skip with one that removes the plugin
	// altogether.
	if config.AccessPolicy != "" {
		config.AccessPolicy = ""
		config.AccessPolicyInGlobalBlock = true
	}
	return nil
}

// rulesKey is the SDK's own key for the flattened rule table inside
// defaultConfig (wasm-go matcher/rule_matcher.go, RULES_KEY).
const rulesKey = "_rules_"

// liftDelegatedMcpServers folds the ids of every `delegated_mcp_servers`
// entry in `_rules_` into the global block.
//
// The reconciler renders the delegated entry under the MCP route prefix, like
// the policy entry before it, and the SDK's matcher returns the first rule
// whose prefix matches (rule_matcher.go, GetMatchConfig) -- so a request on a
// delegated route is handed the policy entry's config whenever one exists,
// and never sees the delegated entry's. Parsing the ids here is what makes
// them visible to whichever rule the route matches. The empty removal list
// the entry carries is deliberately not lifted: it is scoped to these ids at
// request time (resolveHeadersToRemove), not applied to every route the
// entry's prefix covers.
//
// An entry that does not parse is skipped rather than refused. The same
// entry is parsed again as a rule, where the error has somewhere to go; a
// global-block error here would leave the matcher with a zero-valued global
// and silently switch the plugin off every route (see parseGlobalConfig).
func liftDelegatedMcpServers(rules gjson.Result, config *PluginConfig) {
	for _, rule := range rules.Array() {
		v := rule.Get("delegated_mcp_servers")
		if !v.IsArray() {
			continue
		}
		set, err := parseRouteIDSet(v, "delegated_mcp_servers")
		if err != nil {
			continue
		}
		if config.DelegatedMcpServers == nil {
			config.DelegatedMcpServers = make(map[string]struct{}, len(set))
		}
		for id := range set {
			config.DelegatedMcpServers[id] = struct{}{}
		}
	}
}

// parseOverrideRuleConfig layers one rule's fields onto the global config.
//
// `*config = global` copies the struct, which shares the Keys and Refs map
// headers with global. That is safe only because nothing ever writes to those
// maps after parsing: parseInto always builds a fresh map when a rule
// redeclares local_auth, and never mutates an inherited one in place. Keep that
// invariant -- an in-place insert here would corrupt the global config seen by
// every other rule, and the corruption would be a stale authentication table,
// which is the worst thing in this plugin to get wrong.
func parseOverrideRuleConfig(raw gjson.Result, global PluginConfig, config *PluginConfig) error {
	*config = global
	if err := parseInto(raw, config); err != nil {
		return err
	}
	// A delegated entry's prefix covers every MCP route, delegated or not, so
	// the empty list it renders for its own ids must not become the default
	// for the rest: restore the inherited list, and let resolveHeadersToRemove
	// return nothing for the delegated ids alone.
	if raw.Get("delegated_mcp_servers").IsArray() {
		config.UpstreamRequest.HeadersToRemove = global.UpstreamRequest.HeadersToRemove
	}
	return nil
}

// parseInto applies whatever raw declares onto config, leaving everything else
// as inherited. Called for both the global block and each rule, so "absent
// means inherit" falls out of every field being guarded by an Exists() check.
func parseInto(raw gjson.Result, config *PluginConfig) error {
	if v := raw.Get("route_match_regexes"); v.IsArray() {
		compiled := make([]*regexp.Regexp, 0, len(v.Array()))
		for i, entry := range v.Array() {
			pattern := entry.String()
			if pattern == "" {
				continue
			}
			re, err := regexp.Compile(pattern)
			if err != nil {
				return fmt.Errorf("route_match_regexes[%d]: %w", i, err)
			}
			compiled = append(compiled, re)
		}
		config.RouteMatchRegexes = compiled
	}
	// The flattened id lists, all the same shape. Rebuilt rather than merged
	// so a rule can narrow a list without mutating the global set it copied.
	for _, f := range []struct {
		key string
		dst *map[string]struct{}
	}{
		{"public_routes", &config.PublicRoutes},
		{"authed_routes", &config.AuthedRoutes},
		{"authed_mcp_servers", &config.AuthedMcpServers},
		{"public_mcp_servers", &config.PublicMcpServers},
		{"delegated_mcp_servers", &config.DelegatedMcpServers},
	} {
		if v := raw.Get(f.key); v.IsArray() {
			set, err := parseRouteIDSet(v, f.key)
			if err != nil {
				return err
			}
			*f.dst = set
		}
	}
	if v := raw.Get("access_policy"); v.Exists() {
		config.AccessPolicy = strings.ToLower(v.String())
	}
	if v := raw.Get("status_on_error"); v.Exists() {
		config.StatusOnError = uint32(v.Uint())
	}
	if config.StatusOnError == 0 {
		config.StatusOnError = defaultStatusOnError
	}
	if v := raw.Get("failure_mode_allow"); v.Exists() {
		config.FailureModeAllow = v.Bool()
	}
	if v := raw.Get("failure_mode_allow_authenticated"); v.Exists() {
		config.FailureModeAllowAuthenticated = v.Bool()
	}
	if v := raw.Get("auth_cache"); v.IsObject() {
		if h := v.Get("header"); h.Exists() {
			config.AuthCache.Header = strings.ToLower(h.String())
		}
		if k := v.Get("signing_key"); k.Exists() {
			config.AuthCache.SigningKey = []byte(k.String())
		}
	}
	if v := raw.Get("upstream_request"); v.IsObject() {
		if h := v.Get("headers_to_remove"); h.IsArray() {
			// Rebuilt rather than appended to, so a rule can narrow the list
			// and cannot mutate the global slice it was copied from.
			names := make([]string, 0, len(h.Array()))
			for _, entry := range h.Array() {
				if name := strings.ToLower(strings.TrimSpace(entry.String())); name != "" {
					names = append(names, name)
				}
			}
			config.UpstreamRequest.HeadersToRemove = names
		}
	}
	if v := raw.Get("local_auth"); v.IsObject() {
		if err := parseLocalAuth(v, &config.LocalAuth); err != nil {
			return fmt.Errorf("local_auth: %w", err)
		}
	}
	if v := raw.Get("authz"); v.IsObject() {
		if err := parseAuthz(v, &config.Authz); err != nil {
			return fmt.Errorf("authz: %w", err)
		}
	}
	return nil
}

// parseRouteIDSet reads one flattened id list into a set. String() renders a
// JSON number as its literal, so ids may be written either way; null and ""
// render empty and are refused, since an empty id could never name a route.
func parseRouteIDSet(raw gjson.Result, field string) (map[string]struct{}, error) {
	arr := raw.Array()
	set := make(map[string]struct{}, len(arr))
	for i, entry := range arr {
		id := entry.String()
		if id == "" {
			return nil, fmt.Errorf("%s[%d]: id must not be empty", field, i)
		}
		set[id] = struct{}{}
	}
	return set, nil
}

// parseLocalAuth rebuilds the key tables from scratch whenever the block is
// present. Rebuilding rather than merging is deliberate: a partially inherited
// authentication table would mean a key deleted by an override stays live, and
// there is no use case for a rule extending the global key set.
//
// `keys` / `refs` are read with IsObject() rather than Exists(): gjson reports
// an explicit `null` literal as existing (Type is Null but Raw is the string
// "null"), which would take the branch and then iterate nothing, quietly
// emptying an inherited table.
func parseLocalAuth(raw gjson.Result, local *LocalAuth) error {
	if v := raw.Get("enabled"); v.Exists() {
		local.Enabled = v.Bool()
	}
	// Absent means inherit (the rule layering copies the global block first);
	// an explicit null means "no default", which is how a rule turns the
	// fallback off for its route.
	if v := raw.Get("request_priority_default"); v.Exists() {
		local.RequestPriorityDefault = nil
		local.RequestPriorityDefaultInvalid = false
		if v.Type != gjson.Null {
			local.RequestPriorityDefault = optionalPriority(v)
			if local.RequestPriorityDefault == nil {
				// Same contract as a table entry's `priority`: a plain 32-bit
				// integer or nothing. Never an error -- rejecting the config
				// is not available at this layer (see parseGlobalConfig).
				local.RequestPriorityDefaultInvalid = true
			}
		}
	}
	if v := raw.Get("keys"); v.IsObject() {
		keys := make(map[string]keyEntry)
		var err error
		v.ForEach(func(k, entry gjson.Result) bool {
			accessKey := k.String()
			if accessKey == "" {
				// The legacy cluster token is the row with an empty access key.
				// It never receives a digest, so it can never legitimately be
				// here; refusing it keeps a malformed config from creating a
				// key that matches a credential with no access key at all.
				err = errors.New("keys: empty access_key")
				return false
			}
			digest := entry.Get("digest").String()
			if digest == "" {
				err = fmt.Errorf("keys[%s]: missing digest", accessKey)
				return false
			}
			keys[accessKey] = keyEntry{
				Exp:             optionalUnixSeconds(entry.Get("exp")),
				Digest:          digest,
				UserID:          entry.Get("user_id").Int(),
				Unrestricted:    entry.Get("unrestricted").Bool(),
				McpUnrestricted: entry.Get("mcp_unrestricted").Bool(),
				Priority:        optionalPriority(entry.Get("priority")),
				ID:              optionalID(entry.Get("id")),
			}
			return true
		})
		if err != nil {
			return err
		}
		local.Keys = keys
	}
	if v := raw.Get("refs"); v.IsObject() {
		refs := make(map[string]refEntry)
		v.ForEach(func(k, entry gjson.Result) bool {
			refs[k.String()] = refEntry{
				Exp:             optionalUnixSeconds(entry.Get("exp")),
				Unrestricted:    entry.Get("unrestricted").Bool(),
				McpUnrestricted: entry.Get("mcp_unrestricted").Bool(),
				Priority:        optionalPriority(entry.Get("priority")),
				ID:              optionalID(entry.Get("id")),
			}
			return true
		})
		local.Refs = refs
	}
	return nil
}

// optionalUnixSeconds maps an absent or null `exp` to "never expires".
func optionalUnixSeconds(v gjson.Result) *int64 {
	if !v.Exists() || v.Type == gjson.Null {
		return nil
	}
	seconds := v.Int()
	return &seconds
}

// requestPriorityMax bounds a published priority to what the consuming
// backends accept as a 32-bit scheduling value, on either side of the
// baseline: vLLM validates its header against exactly that range and
// rejects the request otherwise, and ai-proxy negates the value for vLLM,
// so the bound is on the absolute value. Which values an operator may
// publish is the server's to say; this is only what can be carried.
const requestPriorityMax = int64(1<<31 - 1)

// parseRequestPriority is the one spelling of a priority this plugin
// publishes or relays: the JSON literal must be a plain 32-bit integer, a
// negative one placing the caller below the baseline. gjson's Number
// includes fractions and Int() truncates them (`1.9` -> 1, `-0.5` -> 0), so
// the raw literal is parsed instead of the converted value. Returns false
// for anything else.
func parseRequestPriority(raw string) (int64, bool) {
	p, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || p < -requestPriorityMax || p > requestPriorityMax {
		return 0, false
	}
	return p, true
}

// parseAPIKeyID is the one spelling of a key id this plugin relays: a plain
// positive 64-bit integer, the server's api_keys.id. Zero and negatives name
// no row, and a fractional or decorated value is not an id at all -- ParseInt
// would take `+58`, and the server never writes one. Returns false for
// anything else, so the header is dropped rather than forwarded for
// token-usage to report.
func parseAPIKeyID(raw string) (int64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw[0] == '+' || raw[0] == '-' {
		return 0, false
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// optionalPriority maps an absent, null, fractional or out-of-range
// `priority` to "not configured".
//
// Out of range is dropped rather than clipped: a clipped value would schedule
// a caller the server never intended, and silently at that. Dropping it costs
// the caller its priority, which is the same as a server that never published
// one. GPustack validates the range at write time, so this only catches a CR
// edited by hand.
func optionalPriority(v gjson.Result) *int64 {
	if !v.Exists() || v.Type != gjson.Number {
		return nil
	}
	priority, ok := parseRequestPriority(v.Raw)
	if !ok {
		return nil
	}
	return &priority
}

// optionalID maps an entry's `id` -- the key's row id, api_keys.id -- to an
// int64, nil when absent or not a plain integer.
//
// Positive only: the server's ids start at 1, so 0 and negatives are not a
// row and would only mislabel a report. Like priority, an unreadable value
// is "not configured" rather than an error (see parseGlobalConfig for why
// the parser must not reject), and a legacy entry without the field simply
// publishes nothing.
func optionalID(v gjson.Result) *int64 {
	if !v.Exists() || v.Type != gjson.Number {
		return nil
	}
	id, ok := parseAPIKeyID(v.Raw)
	if !ok {
		return nil
	}
	return &id
}

func parseAuthz(raw gjson.Result, authz *Authz) error {
	if v := raw.Get("endpoint_mode"); v.Exists() && v.String() != endpointModeForwardAuth {
		return fmt.Errorf("endpoint_mode %q is not supported, only %q", v.String(), endpointModeForwardAuth)
	}
	if v := raw.Get("endpoint"); v.IsObject() {
		if err := parseEndpoint(v, authz); err != nil {
			return err
		}
	}
	if v := raw.Get("timeout"); v.Exists() {
		authz.TimeoutMillis = uint32(v.Uint())
	}
	if authz.TimeoutMillis == 0 {
		authz.TimeoutMillis = defaultTimeoutMillis
	}

	if v := raw.Get("authorization_request"); v.IsObject() {
		if h := v.Get("allowed_headers"); h.Exists() {
			m, err := buildHeaderMatcher(h.Array())
			if err != nil {
				return fmt.Errorf("authorization_request.allowed_headers: %w", err)
			}
			authz.AllowedHeaders = m
		}
		if h := v.Get("headers_to_add"); h.IsObject() {
			add := make(map[string]string)
			h.ForEach(func(k, val gjson.Result) bool {
				add[k.String()] = val.String()
				return true
			})
			authz.HeadersToAdd = add
		}
	}

	if v := raw.Get("authorization_response"); v.IsObject() {
		if h := v.Get("allowed_upstream_headers"); h.Exists() {
			m, err := buildHeaderMatcher(h.Array())
			if err != nil {
				return fmt.Errorf("authorization_response.allowed_upstream_headers: %w", err)
			}
			authz.AllowedUpstreamHeaders = m
		}
		if h := v.Get("allowed_client_headers"); h.Exists() {
			m, err := buildHeaderMatcher(h.Array())
			if err != nil {
				return fmt.Errorf("authorization_response.allowed_client_headers: %w", err)
			}
			authz.AllowedClientHeaders = m
		}
	}
	return nil
}

func parseEndpoint(raw gjson.Result, authz *Authz) error {
	serviceName := raw.Get("service_name").String()
	if serviceName == "" {
		return errors.New("endpoint.service_name must not be empty")
	}
	servicePort := raw.Get("service_port").Int()
	if servicePort == 0 {
		servicePort = defaultServicePort
	}
	authz.Client = wrapper.NewClusterClient(wrapper.FQDNCluster{
		FQDN: serviceName,
		Port: servicePort,
		Host: raw.Get("service_host").String(),
	})

	path := raw.Get("path").String()
	if path == "" {
		return errors.New("endpoint.path must not be empty")
	}
	authz.Path = path

	if v := raw.Get("request_method"); v.Exists() {
		authz.RequestMethod = strings.ToUpper(v.String())
	} else {
		authz.RequestMethod = http.MethodGet
	}
	return nil
}

// ready reports whether the authorization call can actually be made. A rule can
// switch the plugin on without the global block having supplied an endpoint;
// treating that as "not ready" and failing closed beats dispatching to a nil
// client.
func (a Authz) ready() bool {
	return a.Client != nil && a.Path != ""
}
