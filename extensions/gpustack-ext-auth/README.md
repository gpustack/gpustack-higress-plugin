# gpustack-ext-auth

Authenticates GPUStack API keys at the gateway and defers authorization to the
GPUStack server, except where the server's verdict is a constant of what the
gateway already holds. Replaces upstream `ext-auth` on GPUStack inference
routes; the request/response header contract is upstream's, the configuration
shape is not.

Rationale and trade-offs live in the GPUStack design doc
`designs/API-Key认证简化设计.md`; implementation hazards live in the code
comments. This file documents configuration.

## Status

Implemented: the authorization call, the route gate, marker verification
and minting, local key authentication, the verification cache, identity
assertion, local allow on public, authed and authed_mcp routes, a narrow
fail-open for authenticated callers, and the default request priority. Route
policies travel either as one `matchRules` entry per route or as flattened id
lists (`public_routes` / `authed_routes` / `authed_mcp_servers` /
`public_mcp_servers`), plus the `delegated_mcp_servers` list that keeps the
caller's credential on a delegated MCP server's route; the two modes coexist,
an explicit rule policy winning.

The caller's key id (`X-GPUStack-Api-Key-Id`, gpustack/gpustack#7584) is
relayed from the authorization response or, on a local skip, stamped from
the entry's `id`, for token-usage to report.

The verification cache needs the server to return `X-GPUStack-Key-Ref` on the
authorization response. Until it does, credentials without a digest keep going
to the server on every request, as they do today.

## Placement

Shared state goes in `defaultConfig`; per-route overrides go in the CR's
`spec.matchRules`, keyed by ingress name.

The two are mutually exclusive with a hand-written `defaultConfig._rules_`: a
non-empty `matchRules` *overwrites* `_rules_` wholesale
(`convertIstioWasmPlugin`, `pkg/ingress/config/ingress_config.go`). That matters
because `matchRules` can only express `ingress` / `service` / `domain` — nothing
emits `_match_route_prefix_` — so a catch-all rule cannot live there. It does not
need to: `route_match_regexes` is a plugin-level check, which frees `matchRules`
for the only thing that needs a rule at all, declaring a route's policy.

## Example

```yaml
spec:
  defaultConfig:
    route_match_regexes:
      - "^<namespace>/ai-route-route-"
      # Also covers the hub ingress (mcp-server-hub-mcp); it is listed
      # in authed_mcp_servers under the pseudo id hub-mcp.
      - "^<namespace>/mcp-server-"

    local_auth:
      enabled: true
      request_priority_default: -20 # optional; absent means no fallback
      keys:
        "3192253c1f4a9b7e":
          exp: 1790000000 # Unix seconds; null or absent means never
          digest: "s128$<salt>$<hash>"
          user_id: 7
          id: 58 # the key's api_keys.id; absent on a legacy entry emits no header
          unrestricted: true # absent means false, i.e. ask the server
          mcp_unrestricted: true # absent means false, i.e. ask the server
          priority: 20 # absent means none; ai-proxy translates it per backend
      refs:
        "58": { exp: null, id: 58 } # keyed by api_keys.id

    authz:
      endpoint:
        path: /token-auth
        request_method: GET
        service_name: <gpustack server registry>
        service_port: 80
      timeout: 30000
      authorization_request:
        allowed_headers:
          - { exact: X-Real-IP }
          - { exact: X-Forwarded-For }
          - { exact: x-higress-llm-model }
          - { exact: x-api-key }
          - { exact: cookie }
          - { exact: X-GPUStack-Auth-Token }
          # Required for MCP requests on the non-skipped path: /token-auth
          # identifies the MCP server and the acting organization from these.
          # Only declared headers are forwarded, so omitting them makes
          # restricted MCP requests fail rather than be authorized.
          - { exact: x-gpustack-mcp-server }
          - { exact: X-Organization-Id }
        headers_to_add:
          X-GPUStack-Auth-Token: <derived gateway token>

    upstream_request:
      headers_to_remove: [cookie]

    auth_cache:
      header: x-gpustack-auth-cache
      signing_key: <64 hex chars>

    status_on_error: 403
    failure_mode_allow_authenticated: false

  # One entry per route whose policy the gateway can act on: public, authed
  # and authed_mcp. A route with any other policy needs none: it falls back
  # to defaultConfig, which the route gate has already claimed, and is
  # authorized per request as before.
  matchRules:
    - ingress:
        - <namespace>/ai-route-route-42.internal
        - <namespace>/ai-route-route-42.fallback.internal
      config:
        access_policy: public
    - ingress:
        - <namespace>/ai-route-route-43.internal
        - <namespace>/ai-route-route-43.fallback.internal
      config:
        access_policy: authed
    # MCP routes carry a rule like any model route, one ingress name each
    # (no fallback ingress). mcp-server-12 is allowed_principals and needs
    # no rule: absence means /token-auth evaluates its grants per request.
    - ingress:
        - <namespace>/mcp-server-7
      config:
        access_policy: authed_mcp
```

## Fields

| Field | Meaning |
| --- | --- |
| `local_auth.enabled` | Master switch for local authentication. Off ⇒ every request forwards its credential to the server, as before. |
| `local_auth.keys` | `access_key` → `{exp, digest, user_id, unrestricted, mcp_unrestricted, priority, id}`. Drives authentication, expiry and revocation. |
| `local_auth.refs` | `api_keys.id` → `{exp, unrestricted, mcp_unrestricted, priority, id}`. Validity index only; cannot verify a credential, but gates and invalidates the verification cache. |
| `local_auth.keys.*.id`, `local_auth.refs.*.id` | The key's row id (`api_keys.id`), a positive integer. Written to `X-GPUStack-Api-Key-Id` on the local-skip path so the usage report can name the key row rather than its access key, which a deleted custom key's recreation can reuse (gpustack/gpustack#7584). Absent, null or not a plain positive integer means none, and the header is not written: a legacy entry publishes nothing and the report falls back to the access key. On the server-authorised path the server's own response header of this name is relayed instead (see below). Read live on every request from whichever table answers for the identity. |
| `local_auth.keys.*.unrestricted`, `local_auth.refs.*.unrestricted` | Same field on either table: the key adds nothing to its user's own reach, i.e. its scope admits inference and it names no `allowed_model_names`. Absent means false. Read only on an `authed` route. |
| `local_auth.keys.*.mcp_unrestricted`, `local_auth.refs.*.mcp_unrestricted` | The MCP twin of `unrestricted`: the key's scope admits `mcp` (or `ALL`) and it names no `allowed_model_names`. Absent means false, i.e. ask the server. Read only on an `authed_mcp` route; the two bits are independent, so an inference-only key keeps its model skip and still pays a round trip on MCP. |
| `local_auth.keys.*.priority`, `local_auth.refs.*.priority` | Inference request priority GPustack assigned to the key: an int (`-(2^31-1) ≤ p ≤ 2^31-1`), larger meaning more urgent, `0` the baseline and a negative value below it. Which values an operator may set is the server's to say; this is only what can be carried. Written to `x-gpustack-request-priority` for ai-proxy to translate. Absent, null, fractional or out of range means none, and the header is not written (the literal must be a plain integer: gjson would truncate `1.9` to `1`). Read live on every request from whichever table answers for the identity. |
| `local_auth.request_priority_default` | The numeric value of the server's default request-priority class: what a caller that has no priority of its own runs at. Same range and same "absent, null, fractional or out of range means none" rule as a table entry's `priority`; an unreadable value is reported once per VM and otherwise ignored. Written to `x-gpustack-request-priority` for every request that would otherwise carry none: an entry without a `priority` (or with an unreadable one), a server response without the header, an anonymous caller on a `public` route. The server's own response header always outranks it. No effect while `local_auth.enabled` is false. |
| `authz.endpoint` | `/token-auth` location. `service_name` and `path` are required. |
| `authz.endpoint_mode` | Optional; `forward_auth` is the only accepted value. An explicit `envoy` is rejected at parse time. |
| `authz.timeout` | Milliseconds, default 1000. |
| `authz.authorization_request.allowed_headers` | Client headers forwarded to the authorization call. Matchers: `exact`, `prefix`, `suffix`, `contains`, `regex`. Names always compared case-insensitively. |
| `authz.authorization_request.headers_to_add` | Static headers added to the authorization call. |
| `authz.authorization_response.allowed_client_headers` | Optional; filters headers relayed back on a rejection. |
| `upstream_request.headers_to_remove` | Headers stripped from the request going to the model. On a delegated MCP server's route (its id in `delegated_mcp_servers`) nothing is stripped, whatever this says. |
| `auth_cache.header` | Name of the signed marker header. |
| `auth_cache.signing_key` | HMAC key for the marker. Absent ⇒ the plugin does not touch markers. |
| `status_on_error` | Status returned when the authorization service fails. Default 403. |
| `failure_mode_allow` | Allow **everything** when the authorization service fails, credentialed or not. Default false. |
| `failure_mode_allow_authenticated` | Allow only callers the plugin resolved locally when the service fails. Default false. |
| `route_match_regexes` | Route names this plugin owns. Empty or absent matches nothing. Not anchored implicitly. |
| `matchRules[].config.access_policy` | The route's own policy: `public`, `authed` or `authed_mcp` act locally. Any other value, and absence, mean "authorize at the server". An explicit value here wins over the flattened id lists. |
| `public_routes`, `authed_routes` | Flattened whitelists of model route ids (strings or numbers). A route `ai-route-route-<id>.internal` (or `.fallback.internal`) runs under the named policy when its id is listed and no rule declares `access_policy`. Unlisted ids authorize at the server. See [Flattened route policies](#flattened-route-policies-id-lists). |
| `authed_mcp_servers`, `public_mcp_servers` | The same for MCP server ids: a route `mcp-server-<id>` runs under `authed_mcp` or `public` when listed. The hub has no server row; its ingress `mcp-server-hub-mcp` yields the pseudo id `hub-mcp`, which the reconciler lists like a server's. An empty or null id is rejected at parse time. |
| `delegated_mcp_servers` | MCP server ids whose route is a delegated pass-through: the server behind it authenticates and authorizes the caller itself, so the caller's `cookie` and `x-api-key` are left on the request and nothing from `headers_to_remove` is stripped. A policy list, not a route matcher: it applies by route id whichever `_rules_` entry matched, and it grants no local skip, so the request still authorizes at the server. See [Delegated MCP servers](#delegated-mcp-servers). |

`local_auth`, `authz`, `auth_cache`, `upstream_request` may all be overridden per
rule; a rule inherits whatever it does not redeclare. Redeclaring `keys` /
`refs` / `headers_to_remove` replaces the collection rather than merging.

### `route_match_regexes` is the safety gate

The SDK's rule matcher falls back to the global config when no rule matches, so
"no rule matched" cannot by itself mean "not ours" — everything in
`defaultConfig` would otherwise reach every route on the gateway, other tenants
included. The gate is therefore a plugin-level check against Envoy's
`route_name`, evaluated before anything else.

Empty or absent matches **nothing**: an unconfigured plugin is inert rather than
one that starts authenticating traffic it was never pointed at. Setting it to
`[]` is also how to switch the plugin off without removing the CR.

Patterns are not anchored implicitly. `"^<namespace>/ai-route-route-"` is the
usual shape; the namespace prefix is present only when the ingresses live
outside the gateway's own namespace.

`access_policy` must still appear only on a rule, never in `defaultConfig` —
there it would declare every route's policy to be one route's. The plugin
enforces this rather than trusting it: `parseGlobalConfig` drops the field and
reports the drop once per VM at `warn`.

It is dropped rather than rejected because rejecting is not available at that
layer. wasm-go's rule matcher records a global parse error and carries on as
long as any rule parses, laying every rule over a *zero-valued* global — which
here means an empty `route_match_regexes`, so the plugin matches no route and
the gateway authenticates nothing. Answering a config that widens the skip with
one that removes the plugin outright would be the worse of the two.

### How a caller is named

Four tiers, first hit wins. Every one of them re-checks the identity against
`keys` / `refs` before use, which is why revocation needs no cache-invalidation
step of its own — removing the entry is the whole of it.

| Tier | Source | Covers |
| --- | --- | --- |
| 0 | Signed marker on the request | Any identity, on a redirect pass where `Authorization` has already been replaced |
| 1 | `keys` lookup + one `sha256` | Any key that has a digest. The access key comes from the credential: read from it for `gpustack_<ak>_<sk>`, recomputed by hashing the whole string for a custom key, exactly as `get_key_pair` does |
| 2 | Verification cache in shared data | Keys without a digest — after the server has named them once |
| 3 | No credential at all, public route | Anonymous access |

Anything still unnamed goes to the server with its credential, as before.

### When the authorization call is skipped

Naming the caller is authentication. Whether the call happens at all is a
separate question, and it has one answer: skip it exactly where the server's
verdict is a constant of things the gateway already holds. Three route policies
qualify, and nothing else does.

**`public`** — the server evaluates no policy at all. Scope,
`allowed_model_names` and RBAC are all skipped, and even an unrecognised
credential is let through as consumer `none`.

**`authed`**, for a caller whose key is marked `unrestricted`. After
authentication `/token-auth` evaluates exactly two things on a non-public route:

```python
inference_scope(request, user)                        # the key's scope
model_allowed_for_user(model_name, user.id, api_key)  # model_name in
    # accessible_model_names(user) ∩ allowed_model_names(key)
```

The second term is what the policy settles. `non_admin_user_models` cross-joins
every live non-admin principal with every `PUBLIC`/`AUTHED` route, and an admin
is handed every route unconditionally — so on a route with this policy the
accessible set contains it for *every* caller, and the term is constant-true.
It stays true for exactly the callers this plugin can name: the tables exclude
SYSTEM principals and inactive or deleted ones, which is the same predicate that
view carries.

What is left is the key's own two restrictions, and `unrestricted` is both of
them folded into one bit — the plugin has no use for the difference, since
either the key adds nothing to its user's reach or the server has to be asked.

The flag is re-read from the live table on every request, never carried on a
marker or a cache entry, so a key that gains an `allowed_model_names` or loses
inference scope stops qualifying on the config push that records it, exactly as
a revoked key stops authenticating. That is why a marker minted while the flag
was set does not outlive it: tier 0 names the caller, and the table decides what
they may do.

`allowed_principals` routes are what remain on the server. There the verdict
turns on per-principal grants that are not published to the edge and have no
single invalidation signal — that is authorization proper, and it stays where it
was. So does any key without the flag.

The model header is required for an authed skip even though nothing compares
it. The argument above substitutes "this route is authed" for the server's
"`model_name` is accessible", and the two are the same question only because
that header is what selected this route; with none the server answers 400, and
forwarding is how it keeps doing so. A public skip asks nothing of the model, so
it does not require the header.

**`authed_mcp`** — the authed skip without the model header. An MCP request
carries no `x-higress-llm-model`: the route is selected by its unique
`/mcp/<owner>/<slug>` path, so there is no header whose presence stands in for
"the route was selected" and no model to bind the server's check to. Everything
else is unchanged — resolved, non-anonymous, `mcp_unrestricted` — because on an
authed MCP route the server's own check is likewise scope and key restriction
only.

The family also covers the hub, which has no server slug and therefore no
server row to list. The reconciler names it with the pseudo id its ingress
implies (`mcp-server-hub-mcp` -> `hub-mcp`) and carries that id in
`authed_mcp_servers`, so the plugin resolves it from the route name exactly
like a provider. Its local skip reads the same `mcp_unrestricted` bit, never
`unrestricted`; without it the request goes to `/token-auth`, whose MCP branch
checks only the caller's `mcp` scope for the hub and looks up no per-server
grants.

The bit is not `unrestricted`. That one is the inference scope, and a key whose
scope is inference-only is unrestricted on a model route while still owing the
server a verdict on MCP; reading the old bit for both families would let it
bypass the new `mcp` scope. The two are independent: a key may carry either,
both, or neither, and each family reads only its own.

Two properties of MCP routes follow from the same missing header and are
load-bearing:

- **No marker is minted.** The marker claims require a model, so tier 0 never
  resolves on an MCP route. This is sound only while MCP routes have no
  fallback that replaces `Authorization` — the original credential survives to
  re-authenticate a redirect. Giving MCP such a fallback requires a
  model-independent marker identity first.
- **Server lifecycle travels as the route's rule.** The gateway holds no copy
  of "server enabled / not deleted". Disabling or deleting an MCP server is a
  tightening in the same class as a revocation: it must flush immediately, by
  removing the route's rule (or the route itself). Until the push lands the
  rule still declares the policy and still skips, exactly as a revoked key
  keeps authenticating until its own push lands; the window is bounded by the
  flush. A rule dropped by the CR budget is the same absence as no rule: it
  costs a round trip, never grants a skip.

The remaining limit is consumer fidelity, not safety: a `ref:` identity with no
marker or cache entry behind it cannot be rendered locally, because a custom
key's consumer embeds an access key `refs` does not carry. Those go to the
server, which would have allowed them too.

### A marker is only honoured on the connection it was minted on

Nothing strips a client-supplied `x-gpustack-auth-cache`, and a marker travels
on the **upstream** request — so whoever receives those requests, whether a
worker, an APM or a third-party provider, is handed a fresh bearer for the
caller with every one of them.

What keeps that from being a standing ability to act as that caller is the
`conn` claim: the downstream `<ip>:<port>` the marker was minted on. An internal
redirect runs on that very connection — the client is still waiting on it — so
the pass the marker exists for still resolves, while anyone replaying it is on
a connection of their own and does not.

The value comes from Envoy's `source.address` rather than from a header, so a
client can neither set it nor choose it. Envoy's connection id would be the more
obvious choice and is the wrong one: it is a counter that restarts at zero in
every gateway pod, while a marker signed on one pod verifies on any other, so
two pods hand out colliding ids by construction.

Either side of the comparison being empty is a refusal, not a match. Comparing
two unreadable values would pass, which would disable the check exactly when the
property is unavailable; for the same reason a marker is not minted at all when
the address cannot be read.

The same binding covers the marker the **server** mints. When the plugin cannot
name a caller it forwards the request, and the server signs a marker of its own
with a key this plugin cannot verify — so on the fallback pass the plugin
forwards that marker rather than resolving it locally, and the server is what
checks it. The server has no way to read `source.address`, so the plugin sends
it as `x-gpustack-downstream-conn` on every authorization call: the server binds
its marker to the value it received at mint time and refuses it unless the same
value arrives on the pass that presents it. The header is set from
`source.address` and overwrites any client-supplied copy, so it names the
connection the client is on, not one it asked for. Without this the server's
marker — which carries no such claim of its own — would be replayable from any
connection, the exact gap this plugin's own binding closes for the markers it
signs.

### A fallback pass that outlives its marker is refused, with 503

The marker lives five minutes, and that is deliberate. A redirect that
arrives later was triggered by Envoy's own timeout (`stream_idle_timeout`,
`request_timeout`), which means the primary has already held the request
for at least that long and Envoy has reset the upstream stream as it
redirected: the work is spent, the fallback would spend it again, and the
client has usually timed out as well. Serving that pass is not worth a
longer-lived bearer, so the marker is not made to last.

On such a pass the marker is expired and nothing else can name the caller
(`Authorization` was replaced), so the plugin answers directly with
**503** and a body saying the fallback could not re-establish the caller
(access-log detail `gpustack-ext-auth.fallback_marker_expired`), rather
than sending the server a credential it would reject and relaying a 401
for an API key that is valid. Public routes are exempt — there the caller
need not be named and the server lets an unrecognised credential through — and
so is any request without the redirect marker (`x-higress-fallback-from`): a
first-pass request carrying a stale marker, replayed or beside a cookie,
still goes to the server as before.

Narrow on purpose: only a marker carrying **this plugin's signature** past
its `exp` is refused this way. The server's own marker fails verification
here too, but the server may still accept it, so it is forwarded as before
(gpustack/gpustack#7177).

### A cookie or basic credential suspends tiers 1 and 2

The server's `authenticate_request` is an if/elif chain — basic, then cookie,
then bearer / x-api-key — so whenever one of the first two is present the bearer
is **never reached** there. Naming the caller from that bearer here would answer
a different question than the one this plugin stands in for, so tiers 1 and 2 do
not run and the request goes to the server with its credentials.

Three ways it would otherwise diverge, all silent:

| Request | Server | Without this rule |
| --- | --- | --- |
| Valid cookie + mistyped bearer | Allowed, as the session | **401** |
| Valid cookie + valid bearer | Allowed as the session: consumer names the *user*, and the key's `scope` / `allowed_model_names` do not apply | Allowed as the *key*, with both |
| Expired cookie + valid bearer | **401** — the cookie branch is taken and returns nobody rather than falling through | Allowed |

Tier 0 is exempt. A marker records a decision the server already made, or a
public-route skip, and the fallback pass that reads it is an internal redirect
of the very same request. Tier 3 is unreachable here anyway, since it requires
that no credential at all be present.

The cost is confined to requests carrying both a session and an API key, which
is not a shape any first-party client produces: the console authenticates with
its cookie alone, and a copied code sample runs outside the browser with only
its key.

The verification cache is keyed by `sha256(credential)` and holds the
`api_keys.id` and consumer the server returned. It is written once per
credential rather than per request, read only on the paths that reach tier 2,
and invalidated by `refs` membership rather than by time. An identity absent
from `refs` is never cached: a key created moments ago simply keeps going to the
server until its config push lands, instead of hitting and failing a re-check.

Because a tier-2 hit is a *resolved* identity, a credential that only tier 2 can
name survives a server outage under `failure_mode_allow_authenticated` exactly as
a tier-1 one does — but only once the server has named it, and only in the Envoy
process that heard the answer. A custom key that carries a digest does not need
any of that: tier 1 recomputes its access key from the credential and resolves it
cold, which is what makes an outage survivable for a key nobody has used yet.

This is the plugin's only use of shared data — markers are stateless JWTs — and
its whole footprint is conditional. `refs` is non-empty only where
`GATEWAY_AUTH_ALLOW_CUSTOM_KEYS` is off; in the default configuration custom keys
carry a digest, resolve at tier 1, and both the read and the write short-circuit
before touching shared data. The cache is inert there and stores nothing.

Where it is live, shared data has no TTL, no delete and no way to enumerate keys,
so it cannot be swept. A tier-2 hit whose `refs` re-check fails is evicted on the
spot — the credential is in hand and the entry is known dead — by clearing its
value; the platform keeps the key string, so this reclaims a revoked-but-still-
presented entry, not one that is simply never seen again. That residual is bounded
by the distinct switch-off custom credentials a pod sees in its lifetime, with the
live working set inside it bounded by the `refs` byte budget, and is cleared on
restart. If that bound ever stops holding, an expiry stamp inside the value is the
mechanism to add, since the platform offers none.

### Headers the plugin handles itself

Do not declare these; the plugin manages them unconditionally and an entry can
only misconfigure them.

| Header | Handling |
| --- | --- |
| `X-Mse-Consumer` | Client copy removed on the way in, authoritative value stamped on the way out. Name is hard-coded, matching every other Higress plugin. |
| `x-gpustack-auth-cache` | Forwarded to the authorization call and relayed to the upstream request. |
| `x-gpustack-downstream-conn` | Sent on every authorization call from Envoy's `source.address` (overwriting any client-supplied copy) so the server can bind its marker to the client connection. Lives only on the authorization call and is excluded from upstream relay regardless of `allowed_upstream_headers`. |
| `x-gpustack-route-name` | Sent on the authorization call when the matched Envoy `route_name` is non-empty, carrying the raw pinned route name (namespace prefix included) that the plugin resolved after `DisableReroute()`. Overwrites any client-supplied copy and is omitted when empty. Lives only on the authorization call — never added to the downstream or upstream request, excluded from upstream relay regardless of `allowed_upstream_headers`, and never sent on locally skipped requests. The server uses it to resolve the target resource the same way the edge does (`route_name` -> prefix -> record id). |
| `X-GPUStack-Access-Key`, `X-GPUStack-Key-Ref` | Set when the plugin has resolved an identity; any client-supplied copy is dropped. Excluded from upstream relay regardless of `allowed_upstream_headers`. |
| `X-GPUStack-Api-Key-Id` | Client copy removed on the way in. On the way out: the server's own response header of this name is relayed without needing to be declared (like the marker and the priority), provided its value is a plain positive integer; when the server supplied none, the resolved identity's `id` from `keys` / `refs` is written instead, and when the entry has none the header stays absent. token-usage puts it on the report as `api_key_id` and strips it before the request continues, so it never reaches the model. |
| `x-gpustack-request-priority` | Client copy removed on the way in. On the way out: set from the resolved identity's `priority` when it has one; the server's own response header of this name is relayed without needing to be declared (like the marker), provided its value is a well-formed priority; this is the only source when the identity was the server's to name. When neither produced one and `local_auth.request_priority_default` is set, that value is written instead, so with a default configured the header is never absent; without one it is, which ai-proxy reads as the baseline. |
| `Authorization`, `x-api-key`, `cookie` | Forwarded when the identity is unresolved, stripped when it is not. |

`authorization_response.allowed_upstream_headers` is not supported: every header
this plugin relays has a fixed meaning.

## What the reconciler must populate

Beyond `deleted_at IS NULL`, `keys` and `refs` must exclude:

- **SYSTEM principals.** `cluster.registration_token` is a structurally normal
  `gpustack_<ak>_<sk>` key and is digest-eligible, so the digest predicate will
  not filter it — filter on principal kind explicitly. It is also what ai-proxy
  puts in `Authorization` on every fallback pass, so a SYSTEM key in `keys`
  would make that pass resolve as the system identity.
- **Inactive owners.** The server rejects a deactivated user's key.

Whether a custom key — one whose secret its user supplied — carries a digest is
the server's decision, not a property of the key: it lands in `keys` when the
deployment allows custom keys to be authenticated here, and in `refs` otherwise.
Nothing in this plugin tests for it. An entry with a digest is verified, one
without is only checked for validity, and that is the whole of the rule.

### `unrestricted`

Set it on an entry, in either table, when the key's own two restrictions are
both absent:

```python
(PermissionScope.ALL in key.scope or PermissionScope.INFERENCE in key.scope)
and not key.allowed_model_names
```

Nothing else belongs in it — not the user's admin status, not the route. It is a
property of the key alone, which is what makes it re-derivable on every pass
from the key's own row.

Two directions matter. It is **positive**: absent means "ask the server", so a
reconciler that predates the field, or a rollback to one, costs a round trip
rather than a wrong verdict. And withdrawing it is a **tightening**, in the same
class as a revocation or a route losing `PUBLIC` — it must flush immediately
rather than ride the next tick, because on a skipped route nothing else asks the
server whether the key still qualifies.

It costs exactly 20 bytes (`,"unrestricted":true`) on an entry that is otherwise
105–122, and `mcp_unrestricted` costs another 25, so emit each only when true —
but size the budget as though every entry carries both, because in a default
deployment nearly every one does: a new API key has scope `["*"]` and no
`allowed_model_names`, which is precisely the predicate for both bits.
`KEY_ENTRY_BYTES` therefore has to move from 115 to 160. Under-sizing does not
merely publish fewer keys; it lets the CR outgrow the budget that keeps it under
etcd's object limit, and a refused write freezes the tables — which stops
revocations propagating.

A key left out of the tables still works; it authenticates at the server on
every request.

### `id`

Set it on an entry, in either table, to the key's `api_keys.id`. It is what
the usage report names the key by: the access key is not unique over time,
since a deleted custom key can be recreated under the same access key as a
new row, and only the id settles which row a late report belongs to
(gpustack/gpustack#7584, #7860). It costs ~10 bytes an entry (`,"id":58`),
and must be in the entry budget. On the server-authorised path
(`/token-auth`) the same id must come back as the `X-GPUStack-Api-Key-Id`
response header, which this plugin relays without it having to be declared
(a malformed value is dropped, and the table's id is used instead). A
reconciler that predates the field simply omits it: the entry then publishes
no header, and the report falls back to the access key.

### `priority`

Set it on an entry, in either table, to the key's effective inference request
priority — the key's own value, or its user's default when the key has none —
already folded into one number by the server. Emit it only when configured and
non-zero (`,"priority":20` is ~14 bytes an entry); absent already means none.
On the server-authorised path (`/token-auth`) the same number must come back
as the `X-GPUStack-Request-Priority` response header, which this plugin relays
without it having to be declared (a malformed value is dropped, not forwarded). The plugin never interprets the value: ai-proxy translates it
per backend (gpustack/gpustack#6739).

### `request_priority_default`

Render the **value** of the request-priority class marked `is_default`, once
per CR under `local_auth`, and omit the key entirely when there is no class
table or priorities are not enabled. Which caller has no class is this
plugin's to decide (an entry with no `priority`, an anonymous caller, a server
response without the header), so this is where the default is applied;
ai-proxy only translates a number and must not learn what a default is.

A value, not the class name: the class table travels in the same CR on the
same reconcile tick, so a name would buy no fresher a default, only a second
table and a lookup to resolve it. A change to the default class therefore
lands within one `GATEWAY_AUTH_RECONCILE_INTERVAL_SECONDS`, like any entry
change, and is read from the live config on every request — never carried on
a marker — so nothing waits for a marker to expire.

With this set, do not backfill a user's `request_priority_class_id` with the
default class at creation or on start-up sync: leave it unset and let the
gateway apply the default here. Rows already backfilled keep their meaning.

A default of `0` is indistinguishable from today's behaviour: those requests
already ran at the baseline.

### Route rules

A route gets a `matchRules` entry when its policy is `PUBLIC`, `AUTHED` or
`AUTHED_MCP`, and the entry carries that policy verbatim.

`AUTHED` is the default policy, so this is close to one entry per model route
rather than the handful `PUBLIC` produced — **and that invalidates the reason
`split_cr_budget` serves routes before keys.** Its premise is that routes are
"orders of magnitude fewer of them (one per public model, against one per API
key), so in any realistic mix the keys absorb the variation". Once every route
emits a rule that is no longer true, and because routes are served first the key
table is what gets squeezed: at ~170 bytes a rule against a 1.1 MB budget,
2000 routes cut the key table by 41% and ~6500 routes reduce it to nothing.

The two overflows are also no longer equivalent, which is the other half of the
argument. A route past the budget loses only its authorization skip — its
callers still authenticate locally and the server evaluates policy as it does
today. A key past the budget loses local authentication too, so every one of its
requests carries a credential to the server. Losing a `PUBLIC` rule is the
expensive one, since a public route with no rule needs a live server even for
anonymous traffic.

The ordering that follows is `PUBLIC` rules → key entries → `AUTHED` rules,
rather than all rules → key entries.

Losing either policy is a tightening and flushes immediately, for the same
reason as a withdrawn `unrestricted`: the route is being skipped, so the server
has no other chance to say no.

### MCP routes (`authed_mcp`)

An MCP route carries a `matchRules` entry like any model route, with
`access_policy: authed_mcp` — the authed skip without the model header, gated on
the key's `mcp_unrestricted` bit. One ingress name per entry: MCP routes have no
fallback ingress, so the pairing model rules need does not apply.

The plugin infers no policy from the route family: an MCP server takes the
local skip only when a rule declares `authed_mcp` (or `public`) for it, or its
id appears in `authed_mcp_servers` / `public_mcp_servers`. A default `authed`
server with neither still authorizes at the server per request — the intended
fallback, not a gap. The companion reconciler must therefore emit one of the
two for every server it wants skipped; it cannot rely on the plugin defaulting
an unruled MCP route. (An earlier iteration carried a `route_policy_prefixes`
family default; it was removed because a default granted on the *absence* of a
rule turns a CR-budget drop into a bypass. Both surviving carriers are positive
whitelists, so absence always asks the server.)

At a few dozen servers a rule each costs a few KB against the ~1.1 MB budget,
so the plain rule is a fine carrier. Where the family grows into the thousands
— model routes especially, since `AUTHED` is their default — the
[flattened id lists](#flattened-route-policies-id-lists) carry the same
policies at ~8 bytes an id instead of ~170 a rule. The policy semantics are
identical either way; only the encoding differs.

Everything else is the existing rule contract, unchanged:

- A restricted (`allowed_principals`) server needs no rule: absence means
  `/token-auth` evaluates its grants per request. A `public` server carries
  `access_policy: public` like a public model route.
- Tightening is the removal of the rule (or the route), flushed immediately
  like a revocation. Absence asks the server, so removal is always the safe
  direction.
- A rule dropped by the CR budget is the same absence: the route loses only
  its skip, exactly like a model route past the budget.

#### Hub route

The hub is the one MCP route with no server row. Its ingress is named
`mcp-server-hub-mcp`, so the id the plugin recovers from the route name is
`hub-mcp`; the reconciler lists that id in `authed_mcp_servers`, and does so
even when no provider server is skippable. The policy is therefore carried by
the same flattened list as every other MCP route, with no path special case:
an explicit rule or the other list still wins. The local skip reads
`mcp_unrestricted` exactly as on a provider route, so an inference-only key
still reaches `/token-auth`, where the MCP branch checks only the caller's
`mcp` scope and looks up no per-server grants. The hub's own route name must
still be covered by `route_match_regexes` (the `mcp-server-` prefix covers an
ingress named `mcp-server-hub-mcp`); the route gate decides whether the plugin
acts at all.

### Flattened route policies (id lists)

One `matchRules` entry per route costs ~170 bytes (two ingress names plus the
policy). At thousands of routes that squeezes the key table — the ordering
`split_cr_budget` serves exists to manage exactly that. The flattened mode
carries the same policies as bare id lists at ~8 bytes an id, so a family's CR
cost is flat in its member count:

```yaml
defaultConfig:
  route_match_regexes: ["^<ns>/ai-route-route-", "^<ns>/mcp-server-"]
  # ... local_auth, authz, ...
  _rules_:
    - _match_route_prefix_: ["<ns>/ai-route-route-"]
      public_routes: ["42"]
      authed_routes: ["43", "44"]
    - _match_route_prefix_: ["<ns>/mcp-server-"]
      authed_mcp_servers: ["7"]
      public_mcp_servers: ["8"]
    - _match_route_prefix_: ["<ns>/mcp-server-"]
      delegated_mcp_servers: ["9"]
      upstream_request: {headers_to_remove: []}
```

`_match_route_prefix_` is a wasm-go rule-matcher key (the SDK selects the rule
by route-name prefix); the reconciler writes these `_rules_` entries directly
and leaves `matchRules` empty, since a non-empty `matchRules` overwrites
`_rules_` wholesale. The plugin recovers the id from the route name — stripping
`ai-route-route-` and the `.internal` / `.fallback.internal` suffixes for a
model route, `mcp-server-` for an MCP server — and looks it up in the lists.

The lists are **positive whitelists**, like the key table and like `matchRules`
before them: presence grants the policy, absence asks the server. So a CR
truncated by budget can only drop ids, which costs those routes a round trip —
never a bypass. No completeness attestation or ordering contract is needed.

Compatibility and precedence:

- An explicit `access_policy` on the matched rule always wins over the lists,
  so the per-route `matchRules` mode keeps working unchanged. The two modes can
  even coexist during a migration.
- A restricted (`allowed_principals`) route is simply unlisted: it authorizes
  at the server, no rule or list entry needed.
- The id extraction is a naming contract with the reconciler
  (`gateway/utils.py`): `ai-route-route-<id>.internal`, its `.fallback.internal`
  sibling, and `mcp-server-<id>`. The fallback suffix is stripped before the
  plain one so the id is recovered whole.

### Delegated MCP servers

A **delegated** MCP server is one whose authorization is left to the server
behind its route: the built-in helper, which authenticates the caller from the
credential on the request and authorizes each tool call per caller. For the
helper to do that, the caller's `cookie` and `x-api-key` have to reach it, so
the reconciler renders one more `_rules_` entry, `delegated_mcp_servers`, with
`upstream_request.headers_to_remove: []`.

The plugin reads the entry as a policy list keyed by route id, not as the
route matcher it is rendered under. The entry shares `_match_route_prefix_`
with the policy entry before it, and the SDK hands a request the **first**
rule whose prefix matches (`matcher/rule_matcher.go`, `GetMatchConfig`), so a
delegated route is served under the policy entry whenever one exists. The
global parse therefore lifts the listed ids out of `_rules_` into the block
every rule inherits, and the request path resolves the removal list against
the route's id: nothing is stripped on a listed server's route; every model
route, the hub, and an MCP server not listed keep their configured list,
whichever entry matched them. The entry's own `[]` is never applied to the
routes its prefix covers beyond its ids.

The list grants no local skip. A delegated route carries no policy of its own,
so it resolves none and authorizes at the server on every request, exactly as
before; `X-Mse-Consumer` stamping, `allowed_headers`, the credential handling
on the authorization call and the fail-closed rule for `authed_mcp` routes are
unchanged.

Compatibility: a plugin that predates the list parses the entry as an ordinary
rule with an unknown key. Its `headers_to_remove: []` is then live on the MCP
routes it is matched under, which is every MCP route when no policy entry
precedes it. The reconciler therefore renders the entry only once the gateway
runs a plugin that scopes it (0.7.0 and later).

### Digest constructions

Two are accepted, distinguished by the value's own prefix.

| Prefix | Layout | Length |
| --- | --- | --- |
| `sha256` | `sha256$<32 hex salt>$<64 hex hash>` — as the server stores it | 104 |
| `s128` | `s128$<same salt>$<b64url hash>`, hash truncated to its leading 16 bytes | 60 |

The second is **derived from** the first, not a separate hash: same salt, same
hashed input, same digest, with the trailing 16 bytes dropped and the remainder
re-encoded. So the server keeps the long form in its database and shortens it on
the way into this config, which means existing keys shrink on the next reconcile
— no migration, and none is possible anyway, since the plaintext needed to
rewrite a stored digest stops reaching the server once its key is authenticated
here.

The hashed input is the same for both: the salt's **text** followed by the
secret, no separator. The salt contributes its text, not the bytes that text
encodes — decoding it first is the obvious-looking mistake and yields a digest
that never matches.

Truncating to 128 bits is not a weakening. The secret being verified is 128 bits
of CSPRNG output, so a second preimage costs 2^128 — exactly what guessing the
secret outright costs. The length is pinned to that and is deliberately not
configurable: it is a constant to reason about, not a knob that can be set to 64
and keep working, silently, at 2^64.

Length matters because this table ships inside a WasmPlugin CR, and etcd caps an
object at ~1.5 MiB: 60 characters instead of 104 is the difference between
roughly 6000 and 8600 keys authenticating at the gateway rather than at the
server. Both figures shrink by about 20% once entries carry both scope flags,
which does not change the comparison — the 44 bytes the truncation saves are
still more than what the flags cost.

A prefix rather than a config field is also what keeps a rollback safe. An older
gateway reading a value it cannot name falls through to the server; one that
recognised `sha256` and then compared a truncated hash against a full one would
reject outright — a 401 rather than a slower path.

The base64url encoding is **unpadded** (22 characters, no trailing `=`), and the
hash's length is checked against the prefix before anything is compared. A value
whose hash is the wrong length for the construction it names — padded, full-length
under `s128`, truncated under `sha256` — is treated as *unusable* rather than as a
mismatch, so the request falls through to the server exactly as an unknown prefix
would. That distinction is the whole point: a wrong length means the writer and
this build disagree about the construction, and spending a permanent 401 on that
would take out every key written that way at once.

Every `matchRules` entry must list **both** ingress names, primary and
`.fallback`; `route_ingress_names_for_plugins` returns both. The route gate must
cover both too, which the shared `ai-route-route-` prefix already does. A route
emitting either `access_policy` must also have `auth_cache.signing_key`
configured, otherwise its fallback pass goes back to needing a live server —
that pass is the one where `Authorization` has already been replaced, so the
marker is the only surviving statement of identity.

`auth_cache.signing_key` must be a dedicated derived key —
`hmac(jwt_secret_key, b"gateway-auth-cache").hexdigest()` — never
`jwt_secret_key` itself, which also signs user sessions, and never the gateway
token, which is transmitted on every request. The plugin HMACs with the literal
characters of the hex digest; it does not decode them.

## Failure behaviour

"Failure" means the authorization call returned status ≥ 500 — Envoy synthesises
503 when it cannot connect, and a timeout surfaces as 502. A 401 or 403 is a
real verdict and is never waived.

| Request during an outage | neither flag | `failure_mode_allow_authenticated` | `failure_mode_allow` |
| --- | --- | --- | --- |
| Identity resolved locally | Rejected | **Allowed** | Allowed |
| Known key, wrong secret | Rejected before the call | Rejected before the call | Rejected before the call |
| Unknown key, or no credential | Rejected | Rejected | **Allowed** |

An allowed request still gets the same rewrites as any other: the consumer is
stamped when the gateway knows it, the client's cookie is stripped, and a marker
is minted so the request survives its own redirect pass.

Both flags default off, so the shipped behaviour is fail closed. The
authenticated form keeps an outage from interrupting legitimate traffic;
authorization is skipped for its duration, so a key valid for one model can
reach another until the server returns. The blanket form additionally admits
callers carrying no credential at all, which on an internet-facing gateway turns
an outage into an open inference proxy.

An `authed_mcp` route is never allowed through by either flag. The server is
the only holder of the provider and tool policy, and a tool call acts with the
caller's authority on data the gateway cannot see, so an outage refuses the
call instead of skipping that check. The flags keep their meaning on model
routes.

Skipped requests are unaffected: they never call the server. An authed route
whose callers all hold unrestricted keys therefore rides out an outage with no
flag set at all, which is the availability `failure_mode_allow_authenticated`
buys for everyone else.

## Observability

A skipped request makes no server call, so nothing in the request path logs
anything by default — the plugin looks the same as if it were not in the chain.
Two signals exist:

- **Always on:** `X-Mse-Consumer` reaches the access log via ai-statistics. A
  correct consumer on a skipped request is proof the plugin ran and named the
  caller.
- **At `debug`:** one line per request naming which tier resolved the caller and
  whether the call was skipped — and under which policy — asserted, or
  credential-forwarding.

Fail-open is logged at `warn` whenever it fires, since a request served without
a verdict is worth seeing without turning the level up. Rejections carry a
`via_wasm::...gpustack-ext-auth.<detail>` response-code detail in the access log.

## Testing

```bash
make -C extensions test PLUGIN_NAME=gpustack-ext-auth
make -C extensions build PLUGIN_NAME=gpustack-ext-auth
```
