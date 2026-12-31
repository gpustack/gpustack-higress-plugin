# gpustack-lb

The **single binary** of the LB plugin framework; `mode` in its config decides
which role it plays:

```text
mode: context   AUTHN/340  read config -> filter -> publish the candidate set
                           into filter state; on non-LB routes it degrades to
                           model-mapper's existing behaviour
  ↓ the capability band (session-affinity 336 / prefix 333 (enterprise) /
    least-load 330 / decision-service 328)
    each append a ranking opinion
mode: finisher  AUTHN/325  read the rankings -> pick a candidate -> write
                           x-higress-target-cluster -> publish the route-target
                           headers (X-GPUStack-Model-Instance) -> buffer the
                           body to rewrite the model name -> book-keeping in
                           onStreamDone
```

The band sits immediately **after** ext-auth (`AUTHN/360`) and gpustack-ip-acl
(`AUTHN/350`): unauthenticated or IP-rejected requests are cut off before
they can touch LB state (inflight counters, redis round-trips, session
writes, health windows). It remains after model-router (`AUTHN/900`, writes
`x-higress-llm-model`) and before ai-proxy (`UNSPECIFIED/100`); both hold
for any AUTHN priority below 360 because the whole AUTHN bucket precedes
UNSPECIFIED.

**Two CRs are structurally necessary**, two binaries are not: the capability
plugins have to run between "publish the candidates" and "make the decision",
and one filter instance cannot be in two places in the chain at once. Merging
the binaries did remove two hand-maintained copies of the wire contract, along
with 112 verbatim-duplicated lines of multipart walking -- which happens to be
the most tedious code in the whole design, and once two copies of it diverge
the only place it shows is an endpoint like `/v1/audio/transcriptions`.

`finisher` is the **only** role on this chain that writes the cluster header,
the **only** one that buffers the body, and the **only** one that writes shared
state.

Design reference: the LB framework design doc §2, §4, §6, §7.

## Prerequisite

A route with LB enabled must have an EnvoyFilter turning on `cluster_header`
routing:

```yaml
patch:
  operation: MERGE
  value:
    route: { cluster_header: x-higress-target-cluster }
```

⚠️ **`candidates` and this patch must be rolled out together and withdrawn
together.** With the former but not the latter, the plugin rewrites the model
name for the candidate it picked while Envoy still rolls its own dice over
`weighted_clusters` -- and when candidates such as `gpt-4o` and `gpt-5` sit side
by side on the same cluster, the rewritten model name and the instance the
request actually reaches disagree, **completely silently**.

### `x-higress-fallback-from` and `x-gpustack-lb-origin` must not be accepted from clients

Both roles treat `x-higress-fallback-from` as proof that the request is an internal
redirect. **Re-selection mode**: when the marker is present together with an
`x-higress-target-cluster` this plugin itself wrote on the previous pass, the
context role excludes that cluster's candidates and republishes the
remainder, and the finisher re-selects among the survivors (the 503
re-selection path — the redirect trigger rides the same per-route
EnvoyFilter as `cluster_header`, see gpustack `routes/plugins/lb`). Without
a surviving target header — a legacy fallback deployment, whose fallback
ingress steers by this very marker, or a forged marker on a request LB never
touched — the context publishes nothing and the finisher strips any
surviving `x-higress-target-cluster`. It is an ordinary request
header, so a client that sets it can bias its own requests' exclusion (or,
on a non-LB route, get LB bypassed) -- and because
`cluster_header` has displaced `weighted_clusters` on this route, no header
means no cluster, which is the 503 that does not flush. The request then hangs
until the client times out.

A client supplying both headers could also attribute its demand to another
deployment. Strip both at the listener before the first pass:

```yaml
# HttpConnectionManager
internal_only_headers:
  - x-higress-fallback-from
  - x-gpustack-lb-origin
```

The finisher accepts only origins whose gauge already exists in the worker
VM. This bounds the number of stats even if both headers reach the plugin.
It cannot authenticate a redirect or prevent spoofing an existing origin.

### The redirect policy must leave the rejection alone -- by header

The per-route redirect policy (Higress `custom_response` / `RedirectPolicy`,
the one gpustack renders next to `cluster_header`) must not re-enter the route
on the plugin's own rejection. The plugin marks that response with
`x-gpustack-lb-reject`; gpustack renders the predicate "any 4xx/5xx AND NOT
that header carrying one of its verdict values (`no_candidate`,
`max_inflight`, `pin_miss`)". Every other 4xx/5xx still re-selects, including the
Envoy-synthesised 503/504 of a dead endpoint or an upstream timeout.

Do **not** use `only_redirect_upstream_code: true` for this: it also stops
failover on connection failures and timeouts, because those are local replies
too. Measured on a route pinned to a dead port with a healthy fallback tier:
the client got Envoy's bare 503 and the fallback was never tried. See "The
rejection path" below for the numbers.

### Fallback tier

Candidates may carry `fallback: true` (rendered by gpustack for targets
that declare fallback status codes). The tier is **ordinal, not
proportional**: fallback candidates take no share of normal traffic — a
normal pass publishes the main tier only — and join the published set
only on a re-selection pass whose surviving main tier is empty. The
redirect trigger rides the **same per-route EnvoyFilter** as
`cluster_header` (`gpustack-lb-<route>`: no response-side marker, no
fallback-path header), and the separate fallback ingress is reclaimed on LB
routes.

### Re-selection budgets

A re-selection is the internal-redirect pass that follows an upstream
failure: the request re-enters the route and the plugin moves it to a
**different** target. Two knobs bound it, one per tier. Both are **per
route** -- they sit in the context CR's `matchRules[].config` next to
`candidates`, which is where gpustack renders them from `plugins.lb` -- and
a value in that CR's
`defaultConfig` acts as the deployment-wide default for routes that omit
them. The finisher never reads either: only the context role decides which
tier a re-selection pass may still enter.

| Field | Default | Description |
| --- | --- | --- |
| `maxReselections` | 0 | How many times a request may be moved to another **main-tier** target |
| `fallbackMaxReselections` | 0 | How many times it may be moved to another **fallback-tier** target after the first one |

They are **not retry counts**. A target is never dispatched twice -- the
tried-clusters exclusion below removes every attempted candidate -- so a
budget of 10 on a three-target route still stops at three attempts. The
unit of accounting is the **dispatch** (one entry of the tried list), not
the candidate record: two targetIds on one cluster are one failure when
that cluster fails, and spend one re-selection. A cluster that serves as
both a main and a fallback candidate cannot say which tier a dispatch went
to and is charged to both.

Both default to **0**, i.e. no re-selection at all, so a route opts in per
tier:

- `maxReselections: 0`: the first failure goes straight to the fallback
  tier (or to the no-candidate rejection when the route has none).
- `fallbackMaxReselections: 0`: the fallback tier's **first** target is the
  whole attempt; raise it to let later fallback targets take over.

A route that relies on re-selection must therefore set `maxReselections`
explicit -- in its matchRule, or once in the **context** CR's
`defaultConfig` for every route (a key in the finisher CR's `defaultConfig`
is never read: that role does not select tiers).

The two tiers are counted independently. Entering the fallback tier is not a
re-selection of the main tier, and spending the main budget never decides
whether a fallback target is reached. When both are spent the plugin
publishes an empty candidate set and answers with the no-candidate
rejection -- on the spot, without spending further redirects. A pool left
empty by the exclusion alone (every target tried) ends the same way, which
is why the budget only ever shortens a chain, never lengthens it.

The route's Envoy `max_internal_redirects` remains as a safety valve. It
has to leave room for the pass that **answers** an exhausted request, which
is itself a redirect: with both budgets at 0 and a fallback tier, dispatch
1 goes to main, redirect 1 dispatches the fallback target, and redirect 2 is
the one the plugin answers with `no_candidate`. So the bound is
`2 + maxReselections + fallbackMaxReselections` on a route with a fallback
tier and `1 + maxReselections` without one -- anything lower and Envoy ends
the request with the last upstream's failure instead of letting the plugin
deliver its verdict.

**Fallback candidates are never narrowed away by a group.** A group narrows
the *main* pool; fallback stays eligible so a group-pinned request can still
reach the route-level fallback pool once its pinned targets fail. Narrowing
them out instead makes the failure path unreachable: a group pinning one
target turns every fallback into dead capacity and the request 503s after
exhausting the redirect budget.

### The tried-clusters header records the service name

On every attempt the finisher appends the chosen candidate to
`x-gpustack-lb-tried`, and a re-selection pass excludes every candidate whose
key is in that list. The key is the **service name alone**
(`mock-a.lbtest.svc.cluster.local`), not the full Envoy cluster name
(`outbound|80||mock-a.lbtest.svc.cluster.local`): the full name is long
enough to threaten Envoy's header size limit, and it embeds a port that an
instance rebuild can change, which would strand the accumulator.

Two consequences worth knowing:

- **Candidates of one cluster share a key.** A provider DNS cluster with many
  endpoints contributes one entry, and excluding it drops all of them — which
  is what a failure on that cluster means.
- **A service name used by two different clusters is a config error.** The
  header records the service name alone, so it could not tell the two apart:
  excluding one would silently drop the other's endpoints. gpustack cannot
  produce that (a registry name encodes the instance identity and the port
  comes from that same instance), so this only catches a hand-written config.

The writer (`recordTriedCluster`) and the comparator (`excludeClusters`) use
the same `triedKey` derivation. Drift between them does not fail loudly: the
header would hold service names while candidates hold full cluster names,
nothing would ever match, and every re-selection pass would see the full pool
again — spending the redirect budget retrying the instance that just failed.

## Configuration

The two roles share one schema and each reads only its own part. **Every knob
appears in exactly one role**, so there is no setting that has to be kept in
sync across both — with exactly one exception, the optional `redis` block, for
a structural reason spelled out under [The state backend](#the-state-backend).

### mode: context

```yaml
defaultConfig:
  mode: context          # context is the default; written out so as not to
                         # depend on the default
  health:
    failOpen: true       # the global config location; matchRules inherit it
  # contextTokens / hasImage need no config here: the estimate arrives in the
  # gpustack_request_context filter state from gpustack-generic-proxy-router
  # (its tokenEstimation block, see below); this role only reads it.
matchRules:
  - ingress: [ai-route-route-2.internal]
    config:
      mode: context
      candidates:
        - cluster: "outbound|80||model-2-12.static"
          targetId: "2"
          kind: instance
          # weight: 10           # the presence of the field is the mode
                                 # switch, see below
          # maxRunningRequests: 8
          # groups: ["vip", "long-context"]
          #   Optional membership, multi-valued. Each entry is the `name` of
          #   a `groups` entry; that group narrows to the candidates listing
          #   it. Absent means "in no group", which every group excludes.
      modelMappers:
        "2":
          "gpt-*": "qwen3-0.6b"
      # groups (optional): deterministic request->pool narrowing — the third
      # section next to candidates / modelMappers. A group is a named matcher;
      # the first whose conditions hold narrows `candidates` before the
      # candidate set is built, so health filtering, failOpen, the capability
      # band and the finisher all operate within the narrowed subset. Headers
      # are read live at 340 — the post-authn view. contextLength prefers the
      # gpustack_request_context.lengthBytes filter-state measurement (written
      # by generic-proxy-router; a body rewrite drops Content-Length) and falls
      # back to the Content-Length header; with no measurement available a
      # length condition does not match. See
      # designs/request-tagging-and-route-rules.md for the full contract.
      #
      # contextTokens is the same condition on the estimated token count of
      # the request text instead of its bytes (BPE over o200k_base, times the
      # router's tokenEstimation.ratio), and hasImage routes on whether the
      # request carries image parts (image_url / input_image / image). Both are
      # measured by gpustack-generic-proxy-router 1.3.0+ by default and
      # published in the request context (filter state); this role never
      # reads the body. Requests the router did not
      # measure (path-driven unless opted in, non-JSON, over its size gate) are
      # "no measurement" and match neither. A group that sets both
      # contextLength and contextTokens is evaluated on bytes only (works
      # everywhere), with a warning at config time.
      #
      # A group's `name` IS its selector: it narrows to the candidates whose
      # `groups` list that name. Required, and unique by last-wins — a
      # redefinition replaces the earlier one in place, so the list order
      # (first match wins) is preserved and a warning is logged. `targets`, the
      # legacy targetId selector, was **removed in 0.4.0**: a group carrying it
      # is now a config error -- list the group's name in candidates[].groups.
      # No group matching (or no groups at all) = the full pool, behaviour
      # identical to before the feature existed.
      #
      # groups:
      #   - name: vip
      #     match:
      #       headers:
      #         - {name: x-api-key, prefix: "sk-vip-*"}
      #       model: "deepseek-r1*"
      #   - name: long-context
      #     match:
      #       contextLength: {min: 65536}
      #   - name: long-prompt
      #     match:
      #       contextTokens: {min: 32000}    # estimated prompt tokens
      #   - name: vision
      #     match:
      #       hasImage: true                 # false is also a condition: "no vision"
      # health.failOpen is inherited from defaultConfig; only write it to turn
      # it off for this route alone:
      # health:
      #   failOpen: false
```

| Field | Default | Description |
| --- | --- | --- |
| `candidates` | none | **Its presence decides whether this route does LB.** Empty or missing = degrade to model-mapper behaviour |
| `candidates[].weight` | absent | **The presence of the field is the criterion switch.** A pointer rather than "treat 0 as absent": `weight: 0` is meaningful -- a canary dialled down to 0% is still healthy and usable, its share is just zero |
| `candidates[].targetId` | empty | Looks up the `modelMappers` group, **and is part of the candidate's scoring identity** — see below. Several candidates may share one cluster and differ only here |
| `candidates[].kind` | `instance` | `provider` must be given explicitly; it cannot be inferred from "there is only one candidate" -- a single-instance self-hosted model also has only one |
| `candidates[].maxRunningRequests` | 0 (unlimited) | The candidate's concurrency cap. Enforced as a **hard** cap by the finisher's atomic check-and-reserve (see below); published on the candidate so the finisher knows the budget. Rejected requests get `reject.capStatus` / `reject.capMessage` (default 429) |
| `modelMappers` | none | Model name mappings grouped by `targetId`; keys within a group use model-mapper syntax (exact / `prefix*` / `*`) |
| `health.failOpen` | `true` | When every candidate has been ejected, pass through rather than reject. With a misconfigured path or a fleet-wide engine restart, it is better to send the request and have it fail than to take the whole route out of service. **Can be set globally in `defaultConfig` and overridden by matchRules** |
| `maxReselections` | 0 | Max times a request may be moved to another **main-tier** target on re-selection; `0` disables main-tier re-selection. Per route here; a `defaultConfig` value is the default for routes that omit it. Read by the **context role only** (the finisher never sees it). See "Re-selection budgets" above |
| `fallbackMaxReselections` | 0 | Max times a request may be moved to another **fallback-tier** target after the first; `0` makes the fallback tier's first target the whole attempt. Same role and locations as `maxReselections` |
| `modelMapping` etc. | — | The existing model-mapper config for non-LB routes; upstream semantics are followed verbatim |

Under `health`, `mode: context` **recognises only `failOpen`**. The threshold,
cooldown and recovery windows are all configured on the finisher -- at the
moment of ejection the finisher stamps both end timestamps into shared state,
and context only reads them, so it never needs to know the window lengths.

#### `maxRunningRequests` is a hard cap (check-and-reserve)

The cap is enforced **in the finisher**, as one atomic operation per backend:
`store.Reserve` checks each candidate's live in-flight count against its
`maxRunningRequests` **and records the +1 in the same operation** — a single
Lua script (`ZCOUNT` + `ZADD`) on redis, a single CAS read-modify-write in
shared data. Concurrent requests can no longer all observe room that only
existed once; the historical soft-cap overshoot
(gpustack/gpustack#6309: "6 concurrent requests against `maxRun: 1`, up to 6
succeeded") is gone.

The walk tries candidates in the finisher's preference order (selection winner
first, then descending combined score with random tie-breaking; without scores,
the remaining candidates follow published order).

##### A full weighted target spills its share (since 0.4.0)

Up to 0.3.x a **weighted** set stopped at the winner: the dice picked A, A
was at its `maxRunningRequests`, the request got a 429 while B sat idle
(gpustack/gpustack#7224: 99:1 with A capped at 1 rejected 4/4; the same
route on round-robin served 10/10). `maxRunningRequests` is a cap on a
target, not a promise to reject, so the walk now continues. The order is the
weighted winner first, then **successive weighted draws without replacement**
over the remaining candidates (a weighted permutation), so with 60/30/10
and A full the walk reaches B or C at 75/25, and the original 60/30/10 is
back the moment A has room — nothing is remembered, each request just rolls
the dice over whoever is left. When **every** target is full the request is
answered with the cap-reject response — `429` by default, message "max
inflight requests reached, please retry later", both configurable as
`reject.capStatus` / `reject.capMessage`. The old conflation of "capped"
with "no healthy model instance" (a 503) is deliberate history.

Details that are choices, not accidents:

- The store's `Reserve` is still the **only** thing that declares a target
  full — the check and the +1 stay one atomic operation per candidate, so the
  hard cap is unchanged. The context role's in-flight snapshot only orders
  the walk (snapshot-full candidates go last); a stale snapshot costs one
  extra reserve step, never an exclusion.
- Main-tier peers are walked before the fallback tier: a full main target
  spills to its main peers first, and reaches the fallback tier only when
  they are full too. All full → the cap-reject response as before.
- `weight: 0` candidates are never drawn (zero share), but they stay at the
  tail of the walk: a canary dialled to 0% is reachable when everything else
  is full, consistent with "usable, zero share".
- The draw is keyed by `x-request-id` like the winner, so a retried request
  walks the same order.
- Unweighted sets are unaffected: their walk already continued past a full
  winner. If a target must not take spill-over traffic, cap **it** with its
  own `maxRunningRequests` — the reserve enforces that the same way.

The reservation is released at `onHttpStreamDone` with the same token
mechanism as before; a crashed gateway's leaked reservations age out via
`maxInflightAgeMs`, which is the bounded-release answer to §6.3's
"miss one release and the instance is wedged" objection. When the backend
itself degrades (dispatch error, redis error reply, CAS budget exhausted) the
reserve **fails open**: the preferred candidate is routed without a
reservation — the old soft-cap behaviour for the duration of the blip, rather
than taking the route out of service over a cache.

Consequently the context role **no longer filters over-cap candidates**: the
snapshot it loads can only be stale by the time the finisher runs, so it is
used for *ranking* (least-load, penalty) only, and the candidate's cap itself
is published on the wire (`maxRunningRequests` on `Candidate`) for the
finisher's reserve.

#### Token estimation for `contextTokens`

`contextTokens` compares the request's **estimated** prompt tokens against
`min` / `max`, the way `contextLength` compares its bytes. The estimate is a
real byte-pair encoding of the request text over OpenAI's `o200k_base`
vocabulary -- messages, system / instructions, tool schemas, Anthropic
`tool_use` / `tool_result`, Responses-API `input`, legacy `prompt`, embeddings
`input`, rerank `query` / `documents` -- times a per-deployment `ratio`.

**This role does not compute it.** The measurement is taken by
`gpustack-generic-proxy-router` (AUTHN/900, requires **1.3.0+**), the one
filter on the chain that reads the body anyway to find the model name, and
published in the request context it writes to filter state
(`gpustack_request_context`, alongside the body length and model name it has
always carried; the `wire` package documents the contract):

| field | set when | meaning |
| --- | --- | --- |
| `estimatedTokens` | a count was produced | `ceil(o200k_base count × ratio)` |
| `hasImage` | the body was examined | image content parts present (`true` / `false`) |

`handleLBMode` reads them (`measure.go`) and never pauses for the body. An
absent field means **no measurement**: the condition does not match, which
routes to the full pool -- fail-open, never a block. This is what a request
gets when the router did not buffer it (a path-driven request unless the
router's `tokenEstimation.bufferPathDriven` is on), the body is not JSON or
not a recognised shape, or it is over the router's
`tokenEstimation.maxBodyBytes`. Filter state rather than a header, like the
rest of the context: it cannot be forged by the client, never reaches the
upstream, and needs no cleanup pass.

Why a vocabulary and not bytes-per-token: a heuristic is wrong by a
*different* factor for prose (+13%), code (−19%) and JSON (−8%) against the
real count, so no single ratio fixes it; BPE's error against the served
model is roughly one constant per model, which is exactly what one ratio
corrects. Measure the constant once from `gpustack-token-usage`'s
`estimated_input_token` versus the upstream `input_token` on
`completed: true` traffic and set the router's `ratio` to their median
quotient. (The alternative, a tokenizer-free calibrator, was measured once
against this count on a Chinese dialogue corpus plus English prose and code:
uncalibrated it over-counts Chinese by 14–42%, and even trained on ~500 real
requests it stays ~4% mean / ~8% p90 off, and needs a per-model feedback loop
the gateway does not have. The benchmark was not kept.)

Images are **not** tokenised (their cost is model-specific and their base64
bytes would swamp the count); they are counted as parts and exposed as the
`hasImage` condition instead, which is what a "vision pool" wants.

##### Body copies and capacity planning

Two multipliers decide what the gateway costs in memory, and neither is
visible in a group's config.

**Workers.** Envoy's `--concurrency` is set by pilot-agent to the container's
CPU limit (rounded up; 2 when no limit is set) unless overridden through
`mesh.defaultConfig.concurrency` in `higress-config`. Every plugin runs **one
wasm VM per worker**. Two plugins estimate -- the router and
`gpustack-token-usage` -- and both use the same estimator
(`gpustack-generic-proxy-router/tokenizer`, shared through a module
replace), whose vocabulary is static tables (`tokenizer/flatbpe`): ~3 MB of
module data copied into each VM's linear memory at instantiation, nothing on
the heap, no load time, nothing to reload on a rebuild. The map-based loader
this replaced cost ~65 MB of heap and ~420 ms per worker VM, per plugin --
with 16 workers that was 2 GB per replica; it is now a rounding error, and
the body-copy accounting above is the whole memory story.

Both plugins rebuild their VM (1000 requests / 200 MiB); that policy is
about the body-copy churn, and a rebuild touches no vocabulary -- it is
static data. The context role carries none either.

**Request-body copies.** Every filter that buffers the body takes **one copy
per in-flight request into each of its worker VMs**, up to its
`maxBodyBytes` (router, finisher and token-usage: 100 MiB each for the
request; token-usage also buffers the *response* up to 10 MiB × 2). The peak
is therefore roughly

```
Σ_plugin  workers × max_concurrent_requests × min(body_size, cap)
```

The **routing** chain reads the body at most **twice** now: the router
(body-driven requests) and the finisher (model rewrite). The finisher skips
its copy when the rewrite would change nothing -- the router publishes the
body's model name and the field it read it from
(`wire.RequestContext.BodyModel` / `BodyModelKey`), and the finisher compares
both with its own `modelKey` and the chosen candidate's; equal means
`DontReadRequestBody`. On a route without a model mapping that is every
request, so a 50 MB multimodal body costs **one** routing copy instead of
three before this moved up -- the context role's copy is gone, the finisher's
is conditional. Never on a fallback pass: the previous pass may have
rewritten the body already. `gpustack-token-usage` is not part of that count:
it takes its own copy (model, stream options and its own estimate text), so
with it enabled a rewritten request holds three copies per worker VM and a
skipped one two; budget for it above. The router's own copy is bounded by
its rebuild policy, and its *measurement* is bounded by
`tokenEstimation.maxBodyBytes` (optional, unset by default): when set, a
larger body is not examined, which also means the encode never runs on it.

Guidance for memory-constrained or multimodal deployments:

- A `contextTokens` / `hasImage` group costs this plugin **nothing** extra
  now; what it costs is the router's encode, which by default runs on every
  body-driven request on its `enableOnPathSuffix` paths (measurement is on
  out of the box there, with no per-route switch: the router is itself the
  routing; `tokenEstimation: null` on the router turns it off). A few ms
  per typical chat prompt, ~8.6x the native time in V8 (52 ms per 64 KiB of
  mixed prose), on the Envoy worker thread; the tokenizer's 4 MiB text cap
  is the per-request ceiling, and the router's optional
  `tokenEstimation.maxBodyBytes` (unset by default) can lower it.
- Multimodal bodies over `tokenEstimation.maxBodyBytes` are not measured, so
  a `hasImage` group cannot route them; use `contextLength` (measured by the
  router from the length, costs nothing) for those routes.
- Pin `mesh.defaultConfig.concurrency` rather than letting it float with the
  CPU limit, so the worker multiplier is a number you chose.
- Watch `wasm.envoy.wasm.runtime.v8.plugin.higress-system.gpustack-model-router.worker_N.memory_size`
  and the `gpustack-lb` one alongside `kubectl top pod`: the finisher has no
  rebuild policy (a rebuild window answers 503 and resets the round-robin
  cursor), so its number only ever rises -- which is why the skip above
  matters more than any threshold.
- token-usage rebuilds its VM at 200 MiB (`WithRebuildMaxMemBytes`); with the
  vocabulary as static tables there is no ~65 MB resident to budget around
  and a rebuild reloads nothing.
- The remaining vocabulary option not implemented, should the ~3 MB of module
  data ever matter: token lengths as one byte with the offsets table built
  by a prefix sum at start-up (−600 KB of binary for <1 ms and 800 KB of
  heap per VM).

#### What matchRules inherit

`mode` and `health.failOpen` are **deployment-level** knobs: put them in
`defaultConfig` and matchRules inherit them when silent, override them when not.
Nothing else is inherited --
`candidates` / `modelMappers` / `modelMapping` are
per-route by definition, and inheriting them is dangerous rather than
convenient: a `candidates` in defaultConfig would turn every route not listed in
matchRules into an LB route, and a `modelMapping` there would silently rewrite
model names on all of them.

The implementation has **no** wholesale `*config = global` copy; every rule is
parsed from scratch and only those two fields are copied across. That
incidentally sidesteps the slice aliasing trap `gpustack-rate-limit` hit (when
an inherited slice has spare capacity, `append` writes back through into the
global config -- see CLAUDE.md).

⚠️ `failOpen` is a `*bool` rather than a `bool` in Config, because when the
global config fails to parse rule_matcher **swallows the error and leaves
`globalConfig` at its zero value**. A bare bool's zero value is `false`, so one
unrelated typo in the global config would silently flip every route to
fail-closed -- from "pass through" to "503" when all candidates are ejected,
with no error anywhere. A pointer's zero value is `nil`, which the reader treats
as the default `true`.

### mode: finisher

```yaml
defaultConfig:
  mode: finisher
  health:
    unhealthyThreshold: 3
    cooldownMs: 10000
    # rampMs defaults to cooldownMs
  maxInflightAgeMs: 600000
  reject:
    status: 503
    message: "no healthy model instance available"
  # Route-target headers: off until a name is configured; once on, they are
  # written on every route the finisher matches, on every path of it. No
  # path settings exist for them.
  clusterNameHeader: "X-GPUStack-Model-Instance"
  routeNameHeader: "X-GPUStack-Route-Name"
```

| Field | Default | Description |
| --- | --- | --- |
| `health.unhealthyThreshold` | 3 | Consecutive-failure threshold during normal operation. **Tightened to 1 during recovery** |
| `health.cooldownMs` | 10000 | How long a candidate stays ejected |
| `health.rampMs` | = `cooldownMs` | Decay window for the recovery-period load penalty |
| `maxInflightAgeMs` | 600000 | In-flight entries older than this are treated as leaked and lazily pruned |
| `reject.status` | 503 | Must be 400–599. A 2xx/3xx is not a rejection: `200` returns a success carrying an error envelope, and `204` is defined to have no body, so Envoy drops the body that has to be non-empty to flush at all |
| `reject.message` | `no healthy model instance available` | **The fallback message must not be removed**; an empty body keeps the response from flushing |
| `modelToHeader` | `x-higress-llm-model-final` | Upstream's default, kept. Measured: no plugin in this repo or in upstream higress's whole plugin set reads this header |
| `enableOnPathSuffix` | the AI endpoints | Gates the **body rewrite only** (model-mapper's setting, kept as-is). It does not narrow the route-target headers |
| `clusterNameHeader` | *(unset — off)* | Receives the service segment of the request's final cluster (`outbound|80\|\|model-2-12.static` → `model-2-12.static`), on every matched route. See [Route-target headers](#route-target-headers) |
| `routeNameHeader` | *(unset — off)* | Receives the Envoy `route_name` property verbatim, on every matched route |

The finisher **needs no matchRules**: its config is entirely deployment-level,
and "does this route do LB" exists in exactly one place, on context. With no
candidate set to read it passes the request through untouched -- so there is no
way for the two CRs' matchRules to fall out of sync.

### Route-target headers

The finisher is the last point on the chain that decides where a request
goes, so it is where that decision is published for the hops that cannot read
Envoy properties. The reader is gpustack's **worker middleware**
(`routes/worker/proxy.py`, `set_port_from_model_name`): a worker can host
several instances of one model, Envoy picked exactly one by the route's
weighted destinations, and the worker cannot see which unless it travels as a
header. It forwards to that instance's serving port; without the header it
passes the request on untouched.

This takes over from **`gpustack-set-header-pre-route`** (AUTHN/90, deprecated),
which did the same projection from the `cluster_name` property as the last
AUTHN hop. By design nothing after the finisher changes the target, so the
finisher's value is the final one; the predecessor's extra filter is one hop
that no longer has to exist.

| Request | Source of the value |
| --- | --- |
| LB route, ordinary selection (`finalizeSelection`) | the chosen candidate's own cluster -- the string just written to `x-higress-target-cluster`, so the two headers cannot disagree |
| LB route, pin (`pinCandidate`) | the pinned candidate's own cluster |
| Non-LB route (no candidate set), legacy fallback pass | the `cluster_name` property, as before |

The derivation is the predecessor's verbatim: the **fourth `|`-separated
segment** of the cluster name, whatever direction or subset, because that is
the string the worker parses. It is therefore not `serviceKey` nor
`clusterFQDN`, which answer other questions for re-selection and pins.

Gate: **the matched route, and nothing else**. The finisher only runs on a
route, so once a header name is configured every path that route carries --
`/model/proxy/<id>/...` generic paths, AI endpoints, anything else -- gets the
headers. This is where the predecessor needed `enableOnPathSuffix` and
`enableOnPathPrefix`: it was a route-less global filter and had to guess from
the path whether a request was model traffic; the finisher knows. The
`enableOnPathSuffix` on this CR is model-mapper's and gates the body rewrite
only; it deliberately has no bearing on these headers.

Off until a header name is configured: an existing finisher CR behaves exactly
as before. Three deliberate differences from the predecessor:

- **No path lists.** Not needed (see above).
- **An underivable header is removed, never written empty.** The worker
  parses a *present* header as a target and answers 404 to an unparsable
  one, where an absent header is a pass-through; the predecessor wrote an
  empty value, turning a diagnostic into an outage. A warning is logged
  instead. Removing rather than skipping matters on a re-entry pass: an
  internal redirect replays the headers, so the previous attempt's target
  would otherwise survive and send the worker to a cluster nobody chose.
- **`Replace`, not `Add`.** An internal redirect replays the headers through
  the whole chain; an append would stack one value per attempt. It also
  overwrites any client-supplied copy -- strip it at the listener
  (`internal_only_headers`) or in the transformer if clients must not
  influence it, as before.

## The state backend

Two pieces of state outlive a single request: the **in-flight count** and the
**passive health verdict**, both per cluster. The finisher writes them, context
reads them and publishes the result with the candidate set, and capability
plugins never touch them at all.

Where they live is configurable:

| Backend | When | Scope |
| --- | --- | --- |
| proxy-wasm shared data | default, no `redis` block | **One Envoy process** |
| Redis | a `redis` block is present | The whole deployment |

Shared data is the zero-dependency default and is enough for a single-replica
gateway that does not mind per-thread accounting. Note what its scope really
is: Envoy runs **one wasm VM per worker thread** and their linear memories are
disjoint, so even one replica already keeps several independent in-flight
counts and health verdicts. A candidate's published `inflight` is the count on
*this* thread, not the instance's real load.

Redis makes both facts deployment-wide. Least-load sees the true aggregate,
`maxRunningRequests` becomes a fleet-wide hard cap rather than a per-process
one, and one replica ejecting a dead instance ejects it for every replica.

```yaml
redis:
  service_name: redis.static
  # service_port omitted on purpose -- see the note under the table
  username: ""
  password: ""
  timeout: 1000
  database: 0
  key_prefix: gpustack_lb
```

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `service_name` | string | Yes | - | Redis service FQDN. For static DNS services the name ends with `.static` |
| `service_port` | int | No | `6379`, or `80` for names ending `.static` | Redis service port. Must be in `[0, 65535]` |
| `username` | string | No | - | Redis username (Redis 6.0+ with ACL enabled) |
| `password` | string | No | - | Redis password |
| `timeout` | int | No | `1000` | Per-command timeout in milliseconds |
| `database` | int | No | `0` | Redis database index |
| `key_prefix` | string | No | `gpustack_lb` | Isolates deployments sharing one Redis. Must not contain braces — it *is* the hash tag, see below |

Field names are snake_case, matching `gpustack-rate-limit` and every other
Higress redis block, rather than this plugin's own camelCase: an operator
configuring redis is copying a block they already have.

⚠️ **Leave `service_port` out for a `.static` name.** That suffix is a Higress
static-DNS registration whose listener port is **80** whatever the backend
speaks, which is what the default resolves to for those names — writing the
familiar `6379` there connects to the wrong port. Spell the port out only for a
`.dns` / `.svc` style service, where the default is 6379.

A `redis` value that is neither an object nor `null` — `redis: []`,
`redis: "yes"`, `redis: 1` — is a **config error**, not "no redis". Reading it
as absent would silently drop the deployment back to per-process shared data
while the operator believed fleet-wide state was on, which is the same rule
`candidates` and `modelMappers` already follow.

### It has to be configured on both CRs

This is the one knob that appears twice, and it is structural rather than an
oversight: the two roles are two separate WasmPlugin resources, so each one
needs its own client. There is no channel through which the context CR could
hand the finisher CR a redis connection.

⚠️ **Configuring it on one side only fails silently.** Context would read a
store nobody writes and the finisher would write one nobody reads, so every
candidate looks idle and healthy forever: selection degrades to the weighted
dice roll / round-robin, and nothing is ever ejected. No error, no log —
the request path works, it just stops being load-aware. Roll the block out to
both CRs together, and take it away from both together.

Within one CR, `redis` is inherited by matchRules exactly like the other
deployment-level knobs — put it in `defaultConfig` and the rules pick it up,
**including the already-initialised client**, so there is no per-rule `Init`.

### Redis key layout

```text
{<key_prefix>}:inflight:<cluster>   ZSET   member=<token>  score=<start ms>
{<key_prefix>}:health:<cluster>     HASH   f=<consecutive fails>
                                           e=<ejected-until ms>
                                           r=<ramp-until ms>
```

The prefix is wrapped in a **Redis Cluster hash tag** on purpose. The read
batches every candidate of a route into one multi-key script — that batching is
the whole reason the read costs one round-trip instead of 2N — and a cross-slot
script is rejected outright under Redis Cluster. Braces pin every key this
plugin writes to a single slot. The sharding given up is worth nothing here:
the key count is bounded by the number of model instances and the values are
tiny.

The in-flight sorted set replaces the shared-data backend's timestamp array
wholesale. `ZADD` / `ZREM` / `ZREMRANGEBYSCORE` need no read-modify-write, so
there is no CAS loop, no retry budget, and none of the "the very first write to
a new key bypasses CAS" window that `state.go` has to document. The health
update is one atomic `HINCRBY`, which is strictly better than the CAS loop it
replaces: a lost reset there let *non-consecutive* failures accumulate into an
ejection.

Inspecting a bucket by hand:

```bash
redis-cli ZRANGE '{gpustack_lb}:inflight:outbound|80||model-2-12.static' 0 -1 WITHSCORES
redis-cli HGETALL '{gpustack_lb}:health:outbound|80||model-2-12.static'
```

### What it costs

The context role has to **wait** for the read, so an LB request carries one
blocking round-trip: it returns `HeaderStopAllIterationAndWatermark` at 340 and
resumes from the redis callback. Since the cap moved into the finisher's
reserve, that role pauses and resumes the same way — so an LB request now
carries **two** blocking round-trips. That is the same shape Higress's own
`prefix_cache` uses and the one `gpustack-rate-limit` already runs in
production; against an LLM request measured in seconds, in-cluster
round-trips well under a millisecond are noise.

The write at `onHttpStreamDone` (release + health outcome, one script) is
**fire-and-forget** and never blocks anything. The reserve's `+1` is not: its
result **is** the routing decision, so it blocks under watermark like the
reads do.

Only the read is batched across candidates. The writes concern exactly one
cluster each, so they are single-key by nature.

### Failure is fail-open

A dispatch error, a redis error reply, a timeout and a malformed reply all
resolve to the same thing: **no state**. Every candidate is published with zero
in-flight and a clean health record, so selection degrades to what it would
have done before any of this existed.

Decoding is all-or-nothing rather than best-effort on purpose. A partial map
would be worse than an empty one — the candidates that did decode would carry
real in-flight counts while the rest carried zero, and least-load would steer
everything at whichever half failed.

⚠️ The honest cost: **for the duration of a Redis outage nothing is ejected
either**, so the black-hole effect passive health exists to prevent can come
back. Taking every LB route out of service because a cache is down is the worse
of the two.

## Why the model name rewrite lives in the finisher

The rewrite is driven by **which candidate was selected**, not by what name the
client sent. When `gpt-4o` and `gpt-5` sit side by side as two candidates on the
same route and the same cluster, the rewrite target is the only thing that
distinguishes them -- and `modelMapping`'s domain does not contain that
information at all.

So this is not a matter of the wrong ordering but of the **wrong criterion**,
and moving model-mapper further down the chain would not fix it.

The mapping is nevertheless **resolved** in context: it finds the `modelMappers`
group for the candidate's `targetId`, looks the target up against the model name
the client sent (the `x-higress-llm-model` header), and fills it into the
candidate's `modelName`. The finisher therefore needs no mapping logic at all,
and the per-request filter state payload does not grow with the mapping table.

`modelMappers` and `candidates` are separate sections because they change at
different rates: adding a model alias should not touch `candidates`, and
adjusting a weight should not touch the mapping table.

⚠️ "First matching prefix" within a group is **not "longest match"**. With both
`"legacy-*"` and `"legacy-coder-*"` present, `legacy-coder-7b` matches the
former -- because `'*'(0x2A) < 'c'`, so `legacy-*` sorts first. This is existing
higress upstream behaviour and the tests pin it down; making longer prefixes win
is only possible by changing the keys themselves.

## Selection logic

```text
candidates carry a weight  ->  hash(x-request-id) % totalWeight dice roll,
                               every scoring opinion ignored
candidates carry none      ->  the capability plugins' opinions are
                               L1-normalised, summed by weight, highest total
                               wins
                               ↓ no capability plugin installed at all
                               built-in round-robin
```

**The criterion is decided by whether the candidates themselves carry a
`weight`**; there is no separate switch field. "Does this route have a business
split" is already encoded in the candidates' `weight`, and adding an enum would
be a second representation of the same fact -- the two would eventually
disagree.

### Candidate identity is `(cluster, targetId)`, not the cluster

gpustack serves several model names on one route from the **same cluster**,
separated only by `targetId` — and since the rewrite target is resolved per
`targetId`, those candidates carry different `modelName` values while sharing a
cluster. So `wire.Candidate.Key()` is what every capability plugin keys its
scores map by, and `combineRanks` looks up.

Keying by cluster alone collapsed them three ways at once:

| | Effect |
| --- | --- |
| Map | The later candidate **overwrote** the earlier, so the scores map had fewer entries than the candidate set |
| Ranking | The duplicate still **consumed a decay step**, pushing every candidate below it one rank down — the distortion hit the whole set, not just the pair |
| L1 sum | `combineRanks` iterates *candidates*, so the shared score was **counted twice**, giving that cluster double the aggregate vote |

And the two then tied exactly, so `bestTotal`'s tie-break chose between them at
random — meaning one sticky session flipped its model rewrite from request to
request, the exact opposite of what session affinity is for.

The cluster stays the right key for **shared state** (in-flight counts, passive
health): those describe the backend, and candidates sharing a cluster genuinely
share one backend. Only the scoring identity needed splitting.

⚠️ **A capability plugin that still keys by cluster does not fail loudly** — it
silently reverts to the behaviour above. This matters most for the separately
shipped enterprise prefix plugin, which has to be rebuilt against the updated
`wire` package.

Two candidates sharing *both* fields are genuinely indistinguishable and are
rejected at config load.

### The weighted sum

```text
total(c) = Σ_entry ( Weight_entry × Scores_entry[c] / Σ_c' Scores_entry[c'] )
```

`c` here is a candidate identified by `Key()`, not a cluster.

The combination model matches llm-d's scorers. Three things happen in this
plugin and are deliberately not delegated to the capability plugins:

1. **L1 normalisation** -- doing it here means a plugin that normalises badly
   cannot dominate the other entries just by writing large numbers. For a
   separately shipped enterprise plugin, this is the only place it can be
   enforced.
2. **The weight default** (`<= 0` becomes 1).
3. **Negative scores treated as 0** (L1 is meaningless over negatives).

An entry with no valid score (it abstained, everything was zero, or the
candidates it scored are all gone) is **skipped whole**, not spread evenly --
spreading would hand a free bonus to the subset in its map, when it actually
said nothing.

**Scoring only a subset is legal**; candidates absent from the map score 0 in
that entry. Prefix affinity is exactly that shape.

**The weight is published by the plugin itself** (`RankEntry.Weight`) rather
than configured here. That is the one divergence from llm-d, motivated by the
distribution boundary: the enterprise prefix plugin is compiled and shipped
separately, so this plugin cannot possibly know in advance what weight to give a
plugin it has never seen. Letting the plugin carry its own weight keeps
"install a new capability plugin" equal to "install one CR". It also means
**priority among the capability plugins carries no meaning** -- a sum is
insensitive to order.

### Why L1 and not min-max

min-max unconditionally maps the best candidate to 1.0 and the worst to 0.0, so
**a one-request difference votes exactly as hard as a thousand-request
difference**. Measured, for two candidates at load 100 vs 101:

| | min-max | L1 |
| --- | --- | --- |
| Load scores | `1.0000 / 0.0000` | `0.5025 / 0.4975` |
| Combined with stickiness (both weights 1) | **stickiness is flipped** | **stickiness holds** |

At load 1000 vs 10 both give way to load. Only L1 can express *how far apart*
the candidates are, and that is the premise on which the weights can be
interpreted at all.

The combination logic is split out as the pure function `combineRanks`, because
it is the one place in this mechanism that is easy to get numerically wrong and
cannot be covered by cluster testing alone.

### Determinism

The candidate order is fixed by context, sorted by full cluster name, and is
**not re-sorted** here. As long as the sort key is stable, the same candidates
plus the same weights always produce the same interval split; otherwise removing
an instance and adding it back would redistribute all the traffic.

`rrCursor` stays in **per-VM memory** rather than shared data: every worker
thread round-robins evenly over the candidate set, and the union of several
independent even rotations is still even -- all that is lost is the global
ordering, which round-robin never promised anyway. Putting it in shared data
would cost a CAS per request for zero benefit. Its initial value is
`rand.Uint64()` rather than 0 -- Envoy's own `RoundRobinLoadBalancer` also uses
a random seed, and its comment gives the reason: several load balancers on one
host marching in step can skew the request distribution badly enough to
overwhelm a backend.

## Book-keeping

`onHttpStreamDone` does two things at once (they already share the same hook,
and on the redis backend they share a single round-trip):

**The in-flight count** is stored per request rather than as a counter — an
array of start timestamps on shared data, a sorted set scored by start time on
redis. A counter cannot be lazily pruned, and the decrement path is the main
failure source for this kind of feature (a stream ending early, a client
disconnecting, an upstream timing out) -- miss one decrement and the counter
only ever grows, eventually **starving that instance for good**. Entries older
than `maxInflightAgeMs` are treated as leaked; the reader applies that horizon
as well as the writer, because a candidate that gets filtered out stops being
selected and therefore stops being pruned.

Selection hands back a **token** identifying the entry, which `onHttpStreamDone`
gives back to release exactly that one. An empty token means nothing was
written, and the release is skipped rather than spending a write on a record
that never existed.

**Passive health** reads `response.flags`, and only failures that did not reach
the application count:

| flag | Counted? | Reason |
| --- | --- | --- |
| UH / UF / UC / NC | ✅ | Never reached the application; points at an unavailable instance |
| Upstream 5xx | ❌ | An application-level error; the instance is alive and ejecting it would be collateral damage (5xx does not appear in flags at all) |
| UT upstream timeout | ❌ | The AI route's route timeout is 0s, so this flag most likely comes from a cluster-level timeout; counting it would eject instances during legitimately long generations |
| DC client disconnect | ❌ | Unrelated to instance health |

⚠️ **One case is undetectable**: the connection is established but nothing ever
comes back (engine OOM / deadlock / still loading, or a worker proxy that
accepts the connection but cannot reach the engine). Nothing appears in flags or
in `code_details`, and the route timeout is 0s. This is a known blind spot.

## Demand metrics

The finisher reports what autoscaling and instance draining need, as Envoy
stats on `/stats/prometheus`. The subject arrives as the label `ai_cluster`
through Higress's built-in tag extractor, so no bootstrap change is needed.

| Metric | Type | `ai_cluster` | Meaning |
| --- | --- | --- | --- |
| `gpustack_upstream_model_lb_origin_inflight` | gauge | `model-<id>` | Unfinished requests first sent to this deployment |
| `gpustack_upstream_model_lb_fallback_inflight` | gauge | `model-<id>` | Unfinished requests it serves for another deployment |
| `gpustack_upstream_model_lb_fallback_started` | counter | `model-<id>` | Requests it was given for another deployment |
| `gpustack_upstream_model_lb_origin_started` | counter | `model-<id>` | Requests admitted for this deployment |
| `gpustack_upstream_model_lb_origin_rejected` | counter | `model-<id>` | Requests answered with the cap rejection |
| `gpustack_upstream_model_lb_uploading_inflight` | gauge | `model-<id>` | Requests an instance of it was chosen for while their body still arrives |
| `gpustack_upstream_model_lb_upstream_inflight` | gauge | service name | Unfinished requests on the entry of a deployment (`model-<id>-0`) or on another gateway |
| `gpustack_upstream_model_lb_upstream_started` | counter | service name | Requests sent to such a service |
| `gpustack_upstream_model_lb_tracking` | gauge | `all` | Present while this gateway reports the metrics above |

- **Worker threads and replicas.** A stat is one atomic value per Envoy
  process, shared by all worker threads. Each gateway replica exports its own,
  so a query has to `sum` over the replicas.
- **Instances.** No metric here is named after an instance. Envoy never frees a stat
  that a plugin defined, and instances get new ids all the time. Envoy's own
  `envoy_cluster_upstream_rq_active`, `envoy_cluster_upstream_rq_pending_active` and
  `envoy_cluster_upstream_rq_total` count them by `cluster_name`
  (`outbound|80||model-<id>-<instance>.static`) and go away with the cluster. They
  begin when a request is sent on. On a generic-proxy route an instance is chosen
  before that, while the body is uploaded; `lb_uploading_inflight` counts those.
- **Streams.** A request counts until its stream is done, including SSE, an
  upstream failure and a client that disconnects.
- **Fallback.** Every internal-redirect pass keeps counting for the deployment
  of the first pass, recorded in `x-gpustack-lb-origin`. Strip both internal
  headers as described above. Redirects stay on the same worker, so the
  original gauge remains available even when re-selection has excluded
  that deployment from the remaining candidates. An unknown origin leaves
  only the serving deployment's fallback demand counted.
- **Only work is demand.** GET, HEAD and OPTIONS requests poll a job or probe an
  endpoint. They count for the instance that has to finish them, and not for
  the deployment, which they must not keep from being idle. A refused one does
  not count either.
- **Only a lack of capacity is a rejection.** `lb_origin_rejected` counts the cap
  rejection (429 unless `reject.capStatus` says otherwise). Requests refused for
  their key, address or path (401, 403, 400, 404) end in an earlier filter and
  appear in no metric.
- **A quota is checked later.** `gpustack-rate-limit` runs after this plugin, so a
  request it refuses is no rejection here, but it is in `lb_origin_started`.
- **Absent is not zero.** A stat does not exist before its first update. Read
  a missing deployment as zero only while `lb_tracking` is present.
- **A crashed VM** never runs its streams' done hook, so what it held stays in
  the gauge until that gateway process restarts. The error is one-sided: it
  overstates demand.
- `candidates[].modelId` (decimal string, optional) names the deployment where
  the service name does not, that is, behind another cluster's gateway.
- **Another cluster needs LB.** A route without a candidate set has no `modelId`,
  and the service name of another cluster's gateway names no deployment. Such a
  request appears in none of these metrics, although `lb_tracking` is present.
  Whoever reads them must not take a missing deployment behind another gateway
  for one without requests, unless its routes have LB enabled.

## A deployment that is starting

A deployment without replicas may be published as one candidate named
`model-<id>-0`, which leads back to the GPUStack Server. The Server starts the
deployment and holds the request. When it answers 503 instead, the request is
re-selected like after any other failure. A response that a backup then gives
carries `X-GPUStack-Fallback-Model` with the backup's model name. No other
response carries it.

## Recovery: cooldown plus a load penalty, not half-open

When the cooldown expires the candidate goes straight back, and **the first real
request is the probe** -- no active probing needed.

"Half-open: allow exactly one in flight" was rejected for two reasons: it needs
a cross-thread CAS test-and-set plus a reliable release path (miss one release
and the instance is wedged for good); and **capacity collapses during a group
recovery** -- instances usually fail together and their cooldowns expire
together, which would pin the whole route's concurrency to the number of
candidates.

Penalty decay is used instead (computed by context from shared state and
published with the candidate set), together with an asymmetric failure threshold
(tightened to 1 during recovery). The real cost of a single instance recovering
is about **one request per cooldown cycle**.

## The rejection path

When the candidate set is empty the plugin **must answer itself** and cannot
rely on Envoy to report the error. Measured: on this route, the 503 Envoy
generates for a missing cluster **does not flush to the client**, and the
request hangs for the full 25.0s until the client times out; under the same
config our own reject returns **a 503 with a JSON body in 0.002s**. Removing the
cluster header is only cleanup.

Three hard requirements (learned the hard way in `gpustack-rate-limit`):

1. Call `DisableReroute()` before rejecting -- this is the **only** place it may
   be called
2. Return `ActionPause` after `SendHttpResponseWithDetail`, not `ActionContinue`
   (the body gets dropped) and not `HeaderStopAllIterationAndWatermark` (it gets
   stuck under watermark waiting for a resume that never comes)
3. The body must be non-empty and valid JSON

A fourth requirement lives outside this plugin: the per-route redirect policy
must leave the rejection alone. The rejection is a local reply; a policy that
redirects by status class alone treats it as one more failure to retry, and the
dead end burns the entire redirect budget. The plugin therefore sets
`x-gpustack-lb-reject` on every rejection (`no_candidate`, `max_inflight`,
`pin_miss`) and
gpustack's predicate excludes responses carrying it. Measured on a group
pinned to one failing target with no fallback tier:

| redirect policy | passes | upstream attempts | client sees |
|---|---|---|---|
| status class only | 11 | 33 | last upstream 503 body, ~0.5s |
| `only_redirect_upstream_code: true` | 2 | 3 | the rejection JSON, ~0.05s -- **but a dead endpoint or timeout no longer fails over either** |
| header exclusion | 2 | 3 | the rejection JSON, ~0.05s, `details=via_wasm::…::gpustack-lb.no_candidate`; dead endpoint / timeout still re-select |

The middle row is why the exclusion is by header: connection failures (UC/UF)
and timeouts (UT) are Envoy-synthesised local replies as well, and those are
exactly the cases re-selection exists for. Without any exclusion the rejection
still ends the request once the budget is spent, so deployments that cannot
render the predicate should keep `max_internal_redirects` low.

## Pins

There are two kinds, told apart by the pin's `mode`:

| Mode | Written for | Finisher |
| --- | --- | --- |
| `job` | a follow-up of an async job (video status / content / cancel) | routes to the named candidate; no selection, **no reserve** |
| `select` | `/model/proxy/{route}-{instance}/...`, the client naming the instance | candidate list fixed to the named one, then the **ordinary reserve path**: `maxRunningRequests` still applies (full = 429) |

In both modes a target that is not in the published set is a `404` with
`x-gpustack-lb-reject: pin_miss`, and the context role skips the
tried-cluster exclusion and the main/fallback tier split (see below).

### Job follow-ups (`mode: job`)

The finisher accepts one input besides selection: a **pin**, left in filter
state under `gpustack_video_pin` ([wire](wire/wire.go), `VideoPin{Target}`)
by `gpustack-generic-proxy-router` for the follow-up requests of an
asynchronous job — video status, content and cancel. The job's native ID
exists on exactly one instance; a follow-up routed by model and re-selected
lands on an instance that has never seen it.

The target names the backend **within the route**. Which service names a
target stands for is `targetPatterns` — unset, it is GPUStack's cluster
naming:

```text
pin 7           candidate service name  model-<model>-7     (any model: the route's)
pin provider-5  candidate service name  provider-5          (exact)
```

```yaml
targetPatterns:            # unset: exactly these two
  - target: '^(\d+)$'
    cluster: 'model-\d+-(\d+)'
  - target: '^provider-(\d+)$'
    cluster: 'provider-(\d+)'
```

A rule is a pair of regexes whose capture groups correspond by position:
what is outside the groups is a regex and takes no part in the mapping,
what is inside a group is the mapped value. The finisher reads it in one
direction only: every candidate's service name is matched against
`cluster`, the groups are interleaved into `target`'s literals, and the
result must equal the pin's target — so instance 7 never matches 71, and
the target compared here is produced by the very `TargetOf` the router
used to write it into the ID. The list **must be the one
`gpustack-generic-proxy-router` carries**, which reads the same rules to
put a target into a wrapped ID; the shared definition is
`wire.TargetPatternsKey`.

The model is deliberately not part of the pin. The caller has a route id,
not a model id — they are different numbers — and it does not need one:
every instance candidate of a route belongs to the route's one model, so
within the published set the instance id is unambiguous. The literal
`provider-` is what tells the two target kinds apart.

The pin is **matched against the published candidate set, nothing else**.
The cluster header written is the candidate's own — port, subset and
resolution suffix included — never a name assembled from the pin. That is
also what bounds the mechanism: a pin can only name a target that is already
a legitimate candidate of this route. One the context role filtered out
(removed, ejected, narrowed away by a group) is a miss, and a miss is a `404`
carrying `x-gpustack-lb-reject: pin_miss` — the job lived in that engine's
memory, and there is no other honest answer.

A pinned request skips `selectCandidate` and `Reserve` entirely:

- there is nothing to select, and the reserve walk's "best is full, try the
  next" is not a degradation here but a guaranteed 404;
- a status poll takes no capacity worth reserving, and answering it `429`
  because the owner sits at `maxRunningRequests` would hide a finished job
  behind a cap that has nothing to do with it;
- a weighted set is overridden: the business split is for new work, and a
  follow-up is not new work.

The chosen candidate is still recorded, so `onHttpStreamDone` reports the
health outcome (a poll that cannot connect to its instance is evidence about
that instance). No in-flight entry is written, so there is nothing to
release. The body is never read.

Three details follow from the pin not being new work:

- **The context role treats a pinned request differently.** It neither
  excludes the clusters already tried (the owner is the only instance that
  can answer, so a retry after a transient failure must reach it again) nor
  applies the main/fallback tier split (a job may have been created on a
  fallback instance while the main tier was down; once main recovers, the
  split would publish main only and turn the healthy owner into a miss).
  Groups and health filtering still apply.
- **The pin is read before the empty-set rejection.** When health or a group
  removed every candidate, a pinned request gets the promised `404` with
  `pin_miss`, not the generic no-candidate 503.
- **The chosen candidate carries its `Probation` flag**, so a pinned poll
  that cannot connect to a just-recovered instance counts with the
  tightened threshold, exactly as a selected request would.

The original self-routing path survives a redirect re-entry in the
`x-gpustack-video-path` request header (Envoy replays request headers on an
internal redirect, the property the tried-clusters header relies on too):
the router restores the pin from it, so the retry reaches the owner instead
of a re-selected instance.

A route without `candidates` has no candidate set, so the pin is not even
looked at: the request passes through to wherever `weighted_clusters` sends
it. Video models therefore need an LB route for follow-ups to be correct;
`gpustack-generic-proxy-router`'s README lists this under the controller
prerequisites.

## Hard constraints

- **`DisableReroute()` must not be called in context mode**: it prevents the
  route from being re-evaluated after the header changes, and the finisher's
  `x-higress-target-cluster` write depends on exactly that. Calling it makes the
  override silently ineffective -- the request keeps using `weighted_clusters`
  with no error anywhere. On the non-LB legacy path it **must** be called
  (upstream model-mapper is followed verbatim).
- **`WithRebuildAfterRequests` is not set**: requests inside the rebuild window
  get a 503 and both roles sit on the LB decision path; also the round-robin
  counter lives in per-VM memory and a rebuild would reset it.
- **A config reload must not reset shared data.** There is deliberately no reset
  function in `state.go` -- measured on a cluster, any configuration change
  causes **every** plugin's extension config to be re-applied, not just the one
  that changed. Copying ai-proxy's `resetSharedData()` would wipe health and
  in-flight state on every scale-out (a dead instance that was just ejected
  returns to the candidate set immediately, plus a thundering herd), and
  scaling is precisely when load most needs to be sensed correctly. The same
  applies to the redis keys, which is why nothing ever deletes them wholesale --
  they carry TTLs and expire on their own.
- **The redis read must stay read-only.** It counts live in-flight members with
  a `ZCOUNT` lower bound instead of pruning the expired ones first. Pruning
  there would be a write on the read path, on every request, for every
  candidate, from the role that is supposed to be a reader. The finisher prunes
  on both of its writes instead, so expired members are cleaned up by the very
  traffic that could create them.
- **The redis callback owns the resume.** It is the only path that resumes the
  request, and the wrapper invokes it exactly once per successful dispatch --
  including when redis errored or timed out, which arrive as a resp error value
  rather than as a missing callback. A failed *dispatch* never pauses in the
  first place. There is no branch on which the request stays parked.

## Tests

```bash
make -C extensions test PLUGIN_NAME=gpustack-lb
```

They cover the weighted intervals' determinism / distribution / zero weights /
order sensitivity, round-robin rotation, tie randomisation, mode normalisation,
candidate ordering and weight presence, `modelMappers` resolution precedence,
config defaults, the rejection body, in-flight pruning, and the flags mask
(which failures count toward health is easy to change wrongly on intuition).

`buildCandidateSet` **became a pure function** when the state moved behind the
store — it takes the loaded state instead of reading it — so the whole filter
is now covered directly: ejection, the concurrency cap, the adaptive penalty
curve (including that P₀ ignores an ejected instance's pile of leaked
entries), fail-open re-admission, and that candidates sharing a cluster share
its state while resolving their own rewrite target. It is the same code on both
backends, so those tests pin redis behaviour too.

On the redis side the pure surface is the config parse, the key layout, the
TTL floors, the leak cutoff shared by reader and writer, and `decodeLoadReply`
— the one place the lua script's wire contract is interpreted, tested against a
hand-built RESP reply so the contract holds without a redis or a wasm host.

`normalizeMode` and `decodeLoadReply` are both split out of their I/O shells as
pure functions for the same reason: host ABI calls (including `LogWarnf`) panic
outside a wasm host, so decision logic buried next to one cannot be unit-tested.
`decodeLoadReply` therefore returns an error for its caller to log rather than
logging itself. For the same reason `selectScored` reads filter state and is out
of unit-test scope.

The route-target headers follow the same split (`routetarget.go`): the service
segment derivation and the config parse / matchRules inheritance
are pure and tested; `writeRouteTargetHeaders` is the thin
host-call shell over them and is out of unit-test scope.

The context-measured group conditions follow it too (`measure.go`):
`measurementsFromContext` (absent / malformed / measured-as-zero) and the
`contextTokens` / `hasImage` evaluation, including the byte-over-token
precedence and its warning, are pure and tested; `readRequestContext` /
`readRequestMeasurements` are the host-call shell. The estimator itself lives in
`gpustack-generic-proxy-router/tokenizer` (shared with gpustack-token-usage;
this binary does not import it) and is tested
there against known tokenisations, every request / response shape it reads,
the 4 MiB cap, and the strict config validation. The finisher's no-rewrite
skip is `needsRewrite` + `routerBodyModel`.
