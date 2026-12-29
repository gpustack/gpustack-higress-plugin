# gpustack-mcp-provider

The gateway half of GPUStack MCP server management. The control plane owns the
policy and renders it into this plugin's CR; the plugin executes it on the
request path and holds no policy data of its own.

Four jobs, in order:

1. **Method allowlist**: only `initialize`, `server/discover`, `tools/list`,
   `tools/call` and `ping` proceed; any other JSON-RPC method is refused with
   a local error.
2. **Tool-level policy** on `tools/call`: `enabled` plus the tool's
   `policy` decide whether the caller may invoke the tool.
3. **Upstream credential injection**: the platform-stored bearer, basic or
   header credential replaces the caller's GPUStack credential.
4. **`tools/list` filtering**: a provider's tool list is narrowed to what this
   caller may use.

Jobs 2 and 4 are skipped on a route whose rule sets
`delegate_authorization: true` (the built-in helper), where the server behind
the route makes those decisions itself, and the `x-gpustack-mcp-decision`
header is left unset. Job 3 follows the rule's `headers_to_remove`, which
such a route sets to `[]` so the caller's credential reaches that server.

It replaces the earlier `gpustack-mcp-header-transformer`, which could only
inject the credential: tool policy needs the request body's `params.name`, so
the credential and the verdict have to live in one plugin. A denied request
never carries the upstream credential.

## Route families

The plugin owns two route families, both under the `mcp-server-` route-name
prefix:

| Family | Ingress | State | Credential |
| --- | --- | --- | --- |
| Provider | `mcp-server-<id>` | Stateful: `Mcp-Session-Id` passes through in both directions, GET is the standalone SSE notification stream, DELETE terminates the session. | The caller's credential is stripped; the server's platform-stored upstream credential is attached. |
| Delegated | `mcp-server-<id>` | Stateful passthrough, like a provider: `Mcp-Session-Id` travels both ways. | The caller's credential is preserved: the server behind the route authenticates and authorizes the caller itself. No tool table, no tool verdict, no `tools/list` filtering. |
| Hub | `mcp-server-hub-mcp` | Stateless: a session id is dropped, and non-POST verbs get 405 with `Allow: POST`. | The caller's credential is preserved for the control plane to authenticate; there is no upstream credential. |

The delegated family is the built-in helper. The control plane renders its
rule with `delegate_authorization: true`, `auth: {type: none}` and
`headers_to_remove: []`, and no `tools`: the helper lists its tools per
caller and authorizes each call itself, so a gateway verdict against an empty
table would deny everything, and filtering its `tools/list` would empty it.
The plugin treats such a route the way it treats the hub's `tools/call`: it
forwards the call and lets the server's own response be the verdict.

The hub is the control plane's aggregate endpoint. It answers discovery from
the caller's governed catalog; the generic-proxy-router dispatches an external
provider's hub `tools/call` to that provider's route by asserting the
`x-gpustack-mcp-server` header the provider ingress matches on, leaving
`:path` on `/mcp-hub`. The hub route has no server row, so it runs on the CR's
global config: no
auth block and no tool table. That is why the caller's credential is preserved
there (the hub authenticates it itself) and why its `tools/list` response is
not filtered (the hub already narrows it to the caller). A hub `tools/call` is
forwarded without the gateway's tool-table check, because that table is empty
for the hub; the control-plane hub applies its own per-caller gate
(`mcp_hub.py:98-155`), including to the built-in assistant's
`gpustack_helper___*` tools. An external provider's call is dispatched to the
provider ingress first, so it matches that route and gets the provider's
tool policy; it does not reach the hub's exemption.

## Position in the filter chain

```text
phase: UNSPECIFIED_PHASE
priority: 115
```

UNSPECIFIED runs after AUTHN/AUTHZ, so `gpustack-ext-auth` (360) and
`gpustack-generic-proxy-router` (900) have already authenticated the caller
and, for a hub `tools/call`, asserted the server header that selected the
provider route. Within
UNSPECIFIED the request chain runs in descending priority: token-usage (400)
→ mcp-provider (115) → ai-proxy (100). The credential and the upstream path
are therefore in place before ai-proxy forwards the request, and token-usage
has captured `:path` -- the public path -- before this plugin rewrites it
(keep this plugin's priority below token-usage's). The response chain is the reverse:
ai-proxy (100) → mcp-provider (115) → token-usage (400), so the usage plugin
sees the request the provider answered.

**Route pinning.** The plugin calls `DisableReroute` at the top of its header
phase on every route it owns. Envoy re-matches the route after a filter changes
headers and continues, and the Ingress that selected this route matches on the
public Exact path plus the router's asserted `x-gpustack-mcp-server`: once
`:path` is the upstream endpoint and the header carries the server id, neither
matches, and an unpinned request lands on the mirror ingress -- the control
plane -- which answers `401` / `404` for a path it does not serve. The property
is per plugin instance; ext-auth's own pin does not cover this filter's rewrites.

**Body copies.** An MCP `tools/call` body is buffered once by this plugin (up
to `maxBodyBytes`, default 10 MiB), in addition to the router's copy and
token-usage's MCP copy. That is three copies per worker VM, each under its own
cap. A follow-up can publish method and tool from the router's filter state so
the downstream plugins need not re-read the body; until then, budget for all
three as described in AGENTS.md.

## CR shape

The control plane renders one WasmPlugin per gateway. `defaultConfigDisable`
keeps it off every route without a match rule, and each MCP server ingress
gets a rule carrying its own auth and tool table:

```yaml
apiVersion: extensions.higress.io/v1alpha1
kind: WasmPlugin
metadata:
  name: gpustack-mcp-provider
spec:
  defaultConfigDisable: true
  failStrategy: FAIL_CLOSE
  phase: UNSPECIFIED_PHASE
  priority: 115
  defaultConfig:
    route_match_regexes: ["^gpustack/mcp-server-"]
  matchRules:
    - ingress:
        - gpustack/mcp-server-7
      config:
        upstream_path: /mcp
        auth:
          type: bearer
          token: "<stored upstream token>"
        tools:
          - name: weather
            enabled: true
            policy: authed
          - name: admin
            enabled: true
            policy: allowed_principals
            users: [7, 9]
    # The built-in helper: the server behind the route authorizes its callers.
    - ingress:
        - gpustack/mcp-server-9
      config:
        auth:
          type: none
        headers_to_remove: []
        delegate_authorization: true
```

`route_match_regexes` is the safety gate: the plugin acts only when Envoy's
`route_name` matches one of the patterns. Empty matches nothing, so a missing
or malformed config leaves the plugin inert. The MCP server id is recovered
from the route name (`mcp-server-<id>`), which is a naming contract with the
control plane.

## Upstream path

The provider ingress carries no `rewrite-target`: it is matched on the
server's public path (`/mcp/<owner>/<slug>`, or `/mcp-hub` for a hub call
dispatched by the router's asserted `x-gpustack-mcp-server` header) and the
server's own endpoint path -- the path of its `endpoint_url` -- is applied
here, from `upstream_path`, the way ai-proxy applies a provider's path. The
rewrite happens in the header phase, so a bodyless GET stream or a session
DELETE is rewritten too, and it keeps the request's query string (MCP clients
may put protocol parameters there). Because the route is already matched when
this plugin runs -- reading `route_name` made Envoy compute it -- changing
`:path` here changes only what the upstream receives; every filter ahead of
this one, ext-auth and token-usage included, saw the public path, which is
what the usage meter records. An absent `upstream_path` (a root endpoint)
leaves `:path` alone; a value that is not an absolute path without a query or
fragment is ignored. The hub route is never rewritten.

A delegated route is a provider route and is rewritten the same way when its
rule carries `upstream_path`; the path rewrite and the header list are
independent.

## Fields

| Field | Meaning |
| --- | --- |
| `route_match_regexes` | Route names this plugin owns. Not anchored implicitly; write `^`. |
| `maxBodyBytes` | Cap on the buffered request body read for the JSON-RPC method and tool name. Default 10 MiB. A larger body is rejected before the plugin runs. |
| `upstream_path` | The server's endpoint path, applied to `:path` on a provider route (query kept). Only an absolute path without `?` or `#` is honoured; absent or invalid means no rewrite. |
| `auth.type` | `none`, `bearer`, `basic` or `headers`. An unknown type injects nothing. |
| `auth.token` | Bearer token, sent as `Authorization: Bearer <token>`. |
| `auth.username`, `auth.password` | Basic credential, sent as `Authorization: Basic base64(user:pass)`. An empty username is valid if the field is present. |
| `auth.headers` | Header name to value, each set on the request. |
| `headers_to_remove` | Request headers stripped before the upstream credential is applied, in the header phase and again in `applyUpstreamAuth`. Absent means `[authorization, x-api-key, cookie]`; present means exactly that list, so `[]` removes nothing. Lower-cased; blanks dropped. |
| `delegate_authorization` | Skip the tool verdict and the `tools/list` filtering on this route and leave `x-gpustack-mcp-decision` unset: the server behind the route authorizes its callers itself. Default false. The header list and the `auth` block still apply. |
| `tools[].name` | The upstream tool name, as the provider knows it. Required; duplicates are rejected. |
| `tools[].enabled` | The control plane's enable switch. Absent means false: a new tool is not callable until approved. |
| `tools[].policy` | `public` (anyone), `authed` (any authenticated caller, also the default when absent) or `allowed_principals` (only a user in `users`). An unknown policy is denied. |
| `tools[].users` | Expanded user ids for `allowed_principals`. The server resolves groups and orgs into this list; the plugin never expands them. |

## Tool policy

The caller is the consumer `gpustack-ext-auth` already stamped:
`<access_key>.gpustack-<user_id>`, or the bare `gpustack-<user_id>` when the
caller has no access key. `none` is the anonymous consumer a public route
produces. There is no separate user-id header on the wire today, so the
consumer is the identity contract.

| Tool state | Anonymous | Authenticated | Granted user |
| --- | --- | --- | --- |
| not in the CR, or `enabled: false` | denied | denied | denied |
| `policy: public` | allowed | allowed | allowed |
| `policy: authed` (or absent) | denied | allowed | allowed |
| `policy: allowed_principals` | denied | denied | allowed |
| unknown policy | denied | denied | denied |

A denied `tools/call` is answered locally with HTTP 403 and a JSON-RPC error
(`-32001`, `tool not allowed`) carrying the request id when the body had one.
It never reaches the provider and never carries the upstream credential.

A route with `delegate_authorization: true` is exempt from this table: no
verdict is made, no decision header is written, and the call travels with
whatever the header list left in place.

## Method allowlist

A JSON-RPC request (a message with an `id`) may use exactly these methods:

| Method | Purpose |
| --- | --- |
| `initialize` | Handshake start. |
| `server/discover` | Discovery. |
| `tools/list` | Tool listing; filtered below on provider routes. |
| `tools/call` | Tool invocation; provider tool policy above. On the hub, forwarded to the control plane's own gate. |
| `ping` | Liveness. |

Any other method is answered locally with HTTP 403 and a JSON-RPC error
(`-32601`) whose message names the rejected method and the full allowed set.
The refusal happens before the upstream credential is applied, so a denied
method never reaches the provider and never carries a credential. MCP's
`resources/*` and `prompts/*` capabilities are deliberately outside the set:
the control plane's tool-level grants do not cover them and they are not
metered.

A **notification** (a message with no `id`) is part of the session lifecycle,
not a capability call. `notifications/initialized` and
`notifications/cancelled` are forwarded on both route families so the MCP
handshake and cancellation work; JSON-RPC forbids a response to a
notification, so the plugin never answers one locally. Other id-less messages
are still judged by the allowlist and the tool policy: an id-less
`tools/call` is policy-checked, and an id-less `resources/read` is denied.

## Credential injection

The rule's `headers_to_remove` is stripped first, in every auth mode including
`none`, at the start of the header phase and again at the start of
`applyUpstreamAuth`; then the configured upstream credential is added. Absent,
the list is `[authorization, x-api-key, cookie]` -- the caller's GPUStack key,
a cookie session and an x-api-key -- which is what keeps an auth of `none`
from forwarding the caller's key to an external MCP server. A rule that names
a list, `[]` included, removes exactly that list and nothing else.

Order matters: `bearer` and `basic` injection, and a `headers` auth naming
`authorization`, always *replace* the header, whatever the list says. So a
list that keeps the caller's `authorization` never lets it coexist with the
upstream one; the choice only matters for an auth of `none`, which is the
delegated form.

Credentials come only from the CR. Nothing is built in, and an unknown auth
type injects nothing: the upstream answers 401 rather than receiving a secret
it was never meant to see.

Two routes preserve the caller's credential, each because the server behind
it authenticates the caller itself: the hub, which is the control plane and
injects nothing, and a delegated server, whose rule says
`headers_to_remove: []` and whose `auth` is `none`.

## Sessions

Provider routes are stateful passthrough. The client's `Mcp-Session-Id`
request header travels to the provider unchanged, and the provider's
`Mcp-Session-Id` response header travels back to the client unchanged;
nothing in this plugin reads it for routing or auth. GET is the standalone
SSE notification stream: the request carries the same upstream credential as
POST, the response is not buffered, and the session id is forwarded both
ways. DELETE terminates the session and the provider's status is preserved
(200 on success, 404 for an unknown or terminated session, 405 when the
provider does not offer termination).

The hub is stateless. It never issues a session id, so an initialize response
carries none; a stray request session id is dropped before the request
reaches the control plane, and a stray response session id is removed before
it reaches the client. Non-POST verbs are answered with 405 and
`Allow: POST`: the hub offers no standalone GET stream and no DELETE
termination. OPTIONS is the exception: it is left for the CORS filter, which
runs earlier in AUTHZ when CORS is enabled, so a preflight is never answered
with 405 by this plugin.

## tools/list filtering

On provider routes, when the request body's method is `tools/list`, the plugin
removes `accept-encoding` so the response is readable, buffers the response,
and filters `result.tools` down to the tools the caller may use. Kept tools
keep their raw bytes (schema included) and every other field is preserved.
Both a JSON body and a `text/event-stream` body are filtered; for SSE, each
event's data payload is rewritten and the event's other lines are kept.

The hub route is not filtered: the hub answers discovery from the caller's
governed catalog, and filtering its response with the hub route's empty tool
table would empty it. A route with `delegate_authorization: true` is not
filtered either: the server behind it lists its tools per caller, and the
rule carries no table to filter by.

A response the plugin can read but cannot parse is forwarded unchanged. This
is fail-open: a malformed `tools/list` is not a privilege escalation, since
the call itself is still gated by the tool policy above.

Filtering is armed by the **POST** body's `tools/list` method. MCP Streamable
HTTP also lets the server deliver the JSON-RPC response on the standalone GET
event stream (the POST then returns 202 with no body); a `tools/list` result
that arrives there is **not filtered** by this build. Invocation is still gated
by the tool policy, so this is disclosure of names and schemas, not an
escalation. Filtering `result.tools` payloads in SSE events on owned routes is
a follow-up.

The 4 MiB response cap is an Envoy encoder buffer limit, not a passthrough
switch: a response past it is not filtered, and the stream may fail with a
500/reset instead of reaching the client unfiltered. Keep tool catalogs below
it.

## Metrics headers

On every route the plugin owns, it drops any client-supplied copy and writes:

| Header | Value |
| --- | --- |
| `x-gpustack-mcp-server` | The MCP server id, recovered from the route name. |
| `x-gpustack-mcp-tool` | The tool name as the caller sent it (`tools/call` only). |
| `x-gpustack-mcp-decision` | `allowed` or `denied` (`tools/call` only). On the hub and on a route with `delegate_authorization: true` it is left unset, because the server behind the route makes the per-caller decision. A client-supplied copy is dropped on every route. |

These are for the access log and `ai-statistics`. They are request headers, so
the edge transformer is responsible for stripping them on routes this plugin
does not own, and for removing them before the request leaves the gateway if
the upstream should not see them.

## Failure behaviour

The plugin never blocks a request it cannot understand: an invalid JSON body
is forwarded with the upstream credential applied, exactly as a pre-policy MCP
route was. Everything the plugin can read but cannot attribute to an allowed
method and tool is denied instead, with a local error and no upstream
credential:

- a JSON-RPC method outside the allowlist (403, `-32601`; the message names
  the rejected method and the allowed set);
- a non-POST verb on the hub route except OPTIONS (405, `Allow: POST`; the hub
  has no GET stream and no DELETE termination);
- a JSON-RPC batch, or an object with no method (400, `-32600`; MCP's
  Streamable HTTP transport does not batch, but a provider may still accept
  one);
- a body with a duplicate object key at any depth (400, `-32600`). gjson reads
  the first value and a provider's JSON parser reads the last, so deciding the
  policy on one and letting the provider act on the other is a bypass;
- a compressed or otherwise unreadable body (415; the wrapper hands a plugin
  no compressed body, so the tool name cannot be evaluated);
- a non-JSON body (415).

On every provider route the rule's `headers_to_remove` is applied in the
header phase, before any body decision, so a request whose body the plugin
cannot read never travels with a header the rule strips. The hub route and a
route with `headers_to_remove: []` keep the caller's credential by
configuration: the server behind each authenticates the request itself.

`failStrategy: FAIL_CLOSE` is recommended in the CR, so a plugin fault does not
turn into an unauthenticated passthrough.
