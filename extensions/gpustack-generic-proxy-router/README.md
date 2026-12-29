# gpustack-generic-proxy-router Plugin

## Introduction

This plugin replaces and extends Higress's built-in `model-router`. It operates in
two complementary modes within a single request lifecycle:

- **Path-driven** (gpustack-specific). When the URL matches the configured
  `prefix` (e.g. `/model/proxy/{id}/...`), `{id}` is looked up in
  `aliasNameMapping` and the resolved model name is written into the
  **routing headers only**. The body is not read or modified. Body-level
  rewrites for the path-driven case are delegated to `gpustack-model-mapper`
  (single responsibility, mirrors higress's router/mapper split). `{id}` may
  also be `{route-id}-{instance-id}` to name the instance — see
  [Naming the instance](#naming-the-instance-modelproxyroute-idtarget).
- **Body-driven** (model-router parity). When the path does not match
  `prefix` but does match `enableOnPathSuffix` (default: the standard OpenAI
  AI endpoints), the `model` field is read from the request body and
  projected into headers, with optional `provider/model` splitting and
  optional `higress/auto` auto-routing. This is a drop-in replacement for
  `model-router`. Both `application/json` and `multipart/form-data` bodies
  are supported (the latter is necessary for `/v1/audio/transcriptions`-
  style uploads).

Body-driven processing uses `ProcessRequestBody` (buffered, not streaming).
The wasm-go streaming wrapper returns `ActionContinue` on every chunk,
which resumes envoy's header iteration before we've written
`x-higress-llm-model` — the AI-route ingress match would then always lose
against the original headers. Buffered restores the `ActionPause` /
`ActionContinue` contract that route re-matching relies on. See
[Memory considerations](#memory-considerations) for the cost trade-off.

> **You must disable Higress's built-in `model-router` when this plugin is
> active**, otherwise both will write `x-higress-llm-model` and the result
> depends on relative `priority`.

## Position in the filter chain

Deployed as `AUTHN/900` — the **first** filter of the GPUStack chain
(model-router's original slot, per gpustack core `gateway/__init__.py`).
The request-side order (Higress sorts by phase bucket, then descending
priority within the bucket):

```text
AUTHN        900  this plugin (gpustack-model-router CR)  writes x-higress-llm-model
AUTHN        810  gpustack-header-transformer             strips untrusted identity headers
UNSPECIFIED  400  gpustack-token-usage                    usage reporting
AUTHN        360  gpustack-ext-auth                       authn, injects x-mse-consumer
AUTHN        350  gpustack-ip-acl                         per-consumer IP ACL
AUTHN        340  gpustack-lb (context)                   publishes the candidate set
AUTHN        336  gpustack-lb-session-affinity            ┐
AUTHN        333  gpustack-lb-prefix (enterprise)         │ capability band: each
AUTHN        330  gpustack-lb-least-load                  │ appends a scored opinion
AUTHN        328  gpustack-lb-decision-service            ┘
AUTHN        325  gpustack-lb (finisher)                  writes x-higress-target-cluster
                                                           + the route-target headers
UNSPECIFIED  100  gpustack-ai-proxy                       provider protocol adaptation
AUTHN         90  gpustack-set-header-pre-route           deprecated: the finisher writes
                                                           these headers now; remove the CR
```

(AUTHN as a bucket runs before the router; UNSPECIFIED after it. Cross-bucket
order therefore does not follow the raw priority numbers.)

## Request tagging (planned)

This plugin is the **entry-classification point** of the chain, and is where
request tagging lives. Tagging turns "what is this request" into a shared
filter-state contract so downstream plugins stop re-implementing matchers:

- rules evaluate request attributes (headers, model name, and — because this
  plugin already buffers the body on `enableOnPathSuffix` paths — exact body
  length) and set tags into the filter state key `gpustack_request_tags`
  (`map[string]string`);
- when a rule needs the body, the tag is set in this plugin's body phase —
  which is safe for every consumer below, because this plugin pauses header
  iteration while buffering, so nothing downstream (810 and below) has run
  its header callback yet;
- consumers reference tags, not raw headers: LB `groups` match on
  `tags` for deterministic routing (#9/#10), `gpustack-token-usage`
  attributes usage by tag (#6738, gpustack issue "header-based usage
  attribution");
- tags are plugin-private filter state, **not** request headers: headers can
  be forged by clients and leak to upstreams;
- fail-open: a rule that does not match sets no tag, and every consumer
  behaves exactly as it does today.

**Implemented**: the measurement half of this design ships today — on every
body-driven path this plugin writes the final body length (post-rewrite)
into the filter state under `gpustack_request_context.lengthBytes`, which
`gpustack-lb`'s `groups` `contextLength` matching reads (with a
`Content-Length` fallback on paths this plugin never buffered). Header
matching in `groups` reads the live request headers at 340 and needs
nothing from this plugin; the tag map remains unbuilt until a value exists
that equals no header (see `designs/request-tagging-and-route-rules.md`).

## Configuration


| Name | Type | Required | Default | Description |
| ---- | ---- | -------- | ------- | ----------- |
| `prefix` | string | No | `/model/proxy/` | Path prefix for the path-driven mode. A trailing `/` is appended if missing. |
| `targetHeader` | string | No | `x-higress-llm-model` | Header to receive the **unsplit** model value (full target in path-driven mode; full body `model` value in body-driven mode). Replaces any existing value. |
| `modelKey` | string | No | `model` | JSON field name / multipart form-name that holds the model identifier in the request body. Will be rewritten when path-driven, or when body-driven `provider/model` split / auto-routing applies. |
| `addProviderHeader` | string | No | - | When set AND the resolved target is `"<provider>/<model>"`, the provider half is written to this header. |
| `modelToHeader` | string | No | - | When set, the model half (after the optional provider split) is also written to this header. |
| `enableOnPathSuffix` | []string | No | OpenAI suffixes (see below) | Gate for **body-driven** mode. Use `"*"` to match every path. |
| `aliasNameMapping` | map[string]string | No | - | Path-driven mapping from `{id}` to the target model name (plain model or `provider/model`). Omit to disable path-driven mode entirely. |
| `autoRouting` | object | No | - | Body-driven `higress/auto` regex routing — see below. JSON bodies only. |
| `maxBodyBytes` | int | No | `104857600` (100 MiB) | Envoy decoder buffer limit. Requests with body larger than this get 413 before the plugin runs. See [Memory considerations](#memory-considerations). |
| `videoRegexes` | []object | No | - | Self-routing video job IDs. Each entry is `{regex, path}`; `regex` must name the capture groups `target` and `origin`, `path` is the upstream path template. Presence enables the video branch. See [Self-routing video job IDs](#self-routing-video-job-ids). |
| `videoIdRewriteOnRouteNamePrefix` | []string | with `videoRegexes` | - | The response `id` is wrapped only when Envoy's `route_name` (namespace stripped) starts with one of these; the digits that follow are the route id. |
| `tokenEstimation` | object \| null | No | **on** with the defaults below | Request measurement for gpustack-lb's `contextTokens` / `hasImage` group conditions. On by default; `null` turns it off. Keys: `encoding` (`o200k_base`; `null` = off), `ratio` (`1.0`), `maxBodyBytes` (unset), `bufferPathDriven` (`false`). See [Request measurement](#request-measurement-tokenestimation-130). |
| `mcp` | object | No | `enabled: true`, `hubPath: /mcp-hub`, `serverHeader: x-gpustack-mcp-server`, `publicPathPrefix: /mcp/`, `defaultOwner: default` | MCP hub method routing, by a gateway-asserted routing header (the way a model route is matched on `x-higress-llm-model`). `server/discover`, `initialize`, `tools/list` and `ping` stay on the hub; a `tools/call` named `<ns>___<tool>` has `params.name` rewritten to `<tool>` and `<ns>` asserted in `serverHeader`; a direct request to `/mcp/{owner}/{slug}` gets the same header, derived from its path (`<slug>` for `defaultOwner`, `<owner>_<slug>` otherwise). Every key is rendered by the control plane; the block is an override surface, not an opt-in. See [MCP hub method routing](#mcp-hub-method-routing). |

Default `enableOnPathSuffix`:

```text
/completions /embeddings /images/generations /audio/speech
/audio/transcriptions /audio/translations /fine_tuning/jobs /moderations
/image-synthesis /video-synthesis /rerank /messages /responses
/tokenize /detokenize /chat/completions/batch
```

The last three are the custom inference endpoints a Generic Proxy route
serves with the model named in the JSON body only; they are matched by
suffix, so `/v1/chat/completions/batch` is listed separately from
`/completions`. A path outside the list is never read for its `model` and
keeps the route Envoy matched first — on a Generic Proxy route that is the
default service, which answers 404 (gpustack/gpustack#7200). ai-proxy will
gain forwarding for these endpoints separately.

`autoRouting` shape:

```yaml
autoRouting:
  enable: true
  defaultModel: "fallback-model"     # used when no rule matched
  rules:
    - pattern: "(?i)\\bcode\\b"      # RE2 regex
      model: "qwen2.5-coder-7b"
    - pattern: "(?i)\\b(image|photo)\\b"
      model: "qwen-vl"
```

When the request body has `"model":"higress/auto"`, the last `role:user`
message content is matched against `rules` in order; first match wins.
Multimodal `content` arrays (`[{type:text,text:...}, {type:image_url,...}]`)
are flattened by picking the last `text` entry. If no rule matches,
`defaultModel` is used; if that is also empty the body is left untouched.
Auto-routing is intentionally not applied to multipart bodies — they have
no `messages` array.

### Plugin Config

```yaml
prefix: "/model/proxy/"
targetHeader: "x-higress-llm-model"
modelKey: "model"
addProviderHeader: "x-higress-llm-provider"
modelToHeader: "x-higress-llm-model-final"
aliasNameMapping:
  qwen-alias: "qwen2.5-7b-instruct"
  openai-alias: "openai/gpt-4"
  whisper-alias: "whisper-1"
autoRouting:
  enable: true
  defaultModel: "qwen2.5-7b-instruct"
  rules:
    - pattern: "(?i)\\bcode\\b"
      model: "qwen2.5-coder-7b"
```

Example outcomes with the config above:

- **Path-driven** `POST /model/proxy/qwen-alias/v1/chat/completions` with JSON
  `{"model":"foo"}` →
  - header `x-higress-llm-model: qwen2.5-7b-instruct`
  - header `x-higress-llm-model-final: qwen2.5-7b-instruct`
  - body **unchanged** (`{"model":"foo"}`). If upstream needs the body's
    `model` field rewritten to `qwen2.5-7b-instruct`, chain
    `gpustack-model-mapper` after this plugin and configure the mapping
    table there.
- **Path-driven + split** `POST /model/proxy/openai-alias/v1/chat/completions`
  with JSON `{"model":"foo"}` →
  - header `x-higress-llm-model: openai/gpt-4` (the *full* target)
  - header `x-higress-llm-provider: openai`
  - header `x-higress-llm-model-final: gpt-4`
  - body **unchanged**
- **Path-driven multipart** `POST /model/proxy/whisper-alias/v1/audio/transcriptions`
  with `model=whisper-foo, file=<bytes>` →
  - header `x-higress-llm-model: whisper-1`
  - body **unchanged** — `model` form-field still `whisper-foo`, `file`
    flows through. The body is never read or buffered, so even large
    audio uploads do not enter wasm memory in path-driven mode.
- **Body-driven** `POST /v1/chat/completions` (no `/model/proxy/` prefix) with
  JSON `{"model":"openai/gpt-4o"}` →
  - header `x-higress-llm-model: openai/gpt-4o` (unsplit original)
  - header `x-higress-llm-provider: openai`
  - header `x-higress-llm-model-final: gpt-4o`
  - body `{"model":"gpt-4o"}` (provider/model split rewrites body)
- **Body-driven autoRouting** `POST /v1/chat/completions` with JSON
  `{"model":"higress/auto","messages":[{"role":"user","content":"write some code"}]}` →
  - header `x-higress-llm-model: qwen2.5-coder-7b`
  - header `x-higress-llm-model-final: qwen2.5-coder-7b`
  - body `{"model":"qwen2.5-coder-7b",...}`
- **Path matched but no body model field** (body-driven mode, e.g.
  `/v1/embeddings` without `model`) → request passes through untouched.
- **Path doesn't match `enableOnPathSuffix`** (e.g. `/healthz`) → body never
  read; request passes through.

### WasmPlugin manifest

A full deployable example lives in [`example.yaml`](./example.yaml).

## Behavior

### Path-driven mode

- The path is matched against `prefix`; the first segment after `prefix`
  (delimited by `/` or end-of-path) is the alias id. Query strings are
  stripped first.
- If `{id}` is empty or not in `aliasNameMapping`, **the plugin falls
  through to body-driven mode** (it does **not** short-circuit). A WARN
  log surfaces the miss for operators to diagnose.
- On a hit, **only the routing headers are written**; the request body is
  not read and not modified. This mirrors higress `model-router`'s
  restraint — body-level model rewrite is the responsibility of
  `gpustack-model-mapper`, which can be chained after this plugin.
- Because path-driven hit never reads the body, it incurs **zero**
  buffered-body memory regardless of upload size — large multipart audio
  uploads stream through.
- **Operator note for multi-model upstreams**: if the upstream selects
  the model from the body's `model` field (vLLM, sglang, OpenAI-compatible
  multi-tenant serving), pair this plugin with `gpustack-model-mapper`
  to translate the body. Single-model upstreams (one model per route)
  don't need mapper.

### Body-driven mode

- Triggered when path doesn't match `prefix` (or `{id}` isn't mapped) **and**
  the path matches `enableOnPathSuffix` **and** the body is JSON or
  multipart-form.
- Reads `modelKey` from the body. Empty / missing → no-op.
- For JSON bodies, when `model == "higress/auto"` and `autoRouting.enable`,
  auto-routing applies (regex over last user message → matched model →
  `defaultModel` fallback).
- `targetHeader` always receives the **unsplit** value (matching path-driven
  semantics). If `addProviderHeader` is set AND the value contains `/`, it
  is split: provider → `addProviderHeader`, model half → `modelToHeader`
  and body `modelKey`.

### MCP hub method routing

The MCP hub is one endpoint, `/mcp-hub`, served by the control plane: it answers
discovery from the tool catalog in the database, while a tool call has to
reach the provider that owns the tool. This plugin reads the JSON-RPC body of
a `POST` to that exact path and routes by `method`:

| Request | Action |
| --- | --- |
| `server/discover`, `initialize`, `tools/list`, `ping` | Forwarded unchanged; the hub route serves them. |
| `tools/call` with `params.name = "<ns>___<tool>"` | `params.name` becomes `<tool>`, the namespace `<ns>` is asserted in `serverHeader` (default `x-gpustack-mcp-server`), and Envoy matches the provider ingress on that header. `:path` stays `/mcp-hub`. |
| A direct request to `/mcp/{owner}/{slug}` (either slash spelling) | The same routing header is asserted with the namespace derived from the path: `<slug>` when `{owner}` is `defaultOwner`, `<owner>_<slug>` otherwise. |
| Anything else | Forwarded unchanged. Invalid JSON, a batch array, a missing method or an unnamespaced name is the hub's to answer. |

This is the model router's own shape, applied to MCP: the routing header's
value is the public identifier the request already carries -- the hub's
namespace for a server, in `params.name` or in the public path -- and the
ingress exact-matches it. The plugin keeps **no table**. A client-supplied copy
of the header is dropped on every request before anything reads it, so only
the two derivations above can set it.

`<ns>` is the control plane's spelling of a server: the bare slug inside the
default Org, `{owner}_{slug}` everywhere else (slugs may not contain `_`, so
the control plane splits it back on the last one). A namespace no provider
ingress matches -- an unknown provider, say -- selects no route and the
request stays on the hub, where the hub's own answer is the verdict. Nothing
of the client's is ever concatenated into a path, which is why the dispatch
needs no grammar check on the segment.

The namespace splits on the first `___`: an upstream tool name can contain
the separator, the provider segment cannot. The rewrite edits only
`params.name`; `arguments` and every other field are preserved.

Because the provider ingress matches on the header rather than on a rewritten
path, every filter after this one -- ext-auth, token-usage -- sees the request
on the path the client sent, and the server's own endpoint path is applied by
`gpustack-mcp-provider` from its rule (`upstream_path`). The usage meter
therefore records `/mcp-hub` for a hub call and `/mcp/<owner>/<slug>` for a
direct one.

```yaml
mcp:
  enabled: true
  hubPath: /mcp-hub
  serverHeader: x-gpustack-mcp-server
  publicPathPrefix: /mcp/
  defaultOwner: default
```

Every key is one the control plane defines -- the hub path, the routing
header, where public paths live, which Org is spelled without a prefix -- and
renders into the block; the defaults are the shipped values, so the block is an
override surface rather than an opt-in. `publicPathPrefix` is where public
paths live (`/mcp/{owner}/{slug}` under it); only that exact two-segment shape
resolves, so a request below the path asserts nothing and keeps its original
route. `defaultOwner` is the Org whose servers are named by the bare slug.

A body with duplicate object keys is refused downstream by `gpustack-mcp-provider`,
so rewriting the first `params.name` cannot be used to smuggle a second one past
the tool policy.

FAIL_OPEN throughout: a body this build cannot read is forwarded on its
original route, never swallowed. The branch is on by default and can be
moved or switched off with the `mcp` block.

### General

- `content-length` is removed whenever the body will be read (body-driven
  branch only), since the rewritten body may have a different size and
  Envoy will re-chunk it.
- **Path-driven hit** is header-only — no body read, no body rewrite, no
  buffer cost.
- **Body-driven** uses **buffered** body processing (not streaming). This
  is not a free choice: in higress's `wasm-go` wrapper the streaming
  variant returns `ActionContinue` on every chunk
  ([plugin_wrapper.go:1031](https://github.com/higress-group/wasm-go/blob/master/pkg/wrapper/plugin_wrapper.go#L1031)),
  which resumes envoy's header iteration before we've had a chance to
  write `x-higress-llm-model`. The buffered path returns `ActionPause`
  until end-of-stream, then `ActionContinue` after the callback finishes
  — which is what lets envoy re-match the route against the header we
  just wrote.
- The `aliasNameMapping` value, the body's `modelKey` value, and an
  auto-routing match may all be plain or `"<provider>/<model>"`. Splitting
  is gated on `addProviderHeader` being configured.
- In body-driven mode, multipart bodies are parsed with stdlib
  `mime/multipart`. Non-target parts (including binary file uploads) are
  passed through to the writer; only the `model` form-field's value is
  rewritten when a provider/model split applies.

### Request measurement (`tokenEstimation`, 1.3.0+)

This plugin is the chain's **only body reader for its own sake**, so it is
also where the request is *measured* for gpustack-lb's `contextTokens` /
`hasImage` group conditions. The context role (AUTHN/340) reads the result
and never pauses for the body; the finisher removes the headers before the
upstream.

**What is written, per request** -- only on paths matching
`enableOnPathSuffix`, the same list that gates body-driven routing:
measurement rides on routing and has no switch of its own (no per-model
list; this plugin *is* the per-model routing). It is **on by default**: a
`contextTokens` / `hasImage` group works the moment it is configured on a
route, with nothing to set on this deployment-level CR -- which the route's
author may not even control. `tokenEstimation: null` (or `encoding: null`)
turns it off for a deployment that runs no such group. Everything goes into
the filter state `gpustack_request_context` (`wire.RequestContext`), the
context the LB band already reads the body length from:

| field | value | set when |
| --- | --- | --- |
| `lengthBytes` | the final body length | whenever this plugin buffered the body |
| `bodyModel` | the model name the **final** body carries, after this plugin's own rewrite (JSON only) | same |
| `estimatedTokens` | `ceil(o200k_base count of the request text × ratio)` | a count was produced |
| `hasImage` | `true` / `false`: image content parts present or not | the body was examined |

An absent field means **not measured**: multipart or non-JSON bodies, an
unrecognised request shape, a body over `maxBodyBytes`, a path-driven
request (unless `bufferPathDriven`), an encoding failure. The consumer reads
it as "the condition does not match" -- the request goes to the full pool,
never to an error. Filter state rather than a request header, like the rest
of this context: it cannot be forged by the client, never reaches the
upstream, and needs no cleanup pass. The contract is in `gpustack-lb/wire`.

Recognised request shapes are the same list `gpustack-token-usage` reads:
chat / messages / responses / completions / embeddings / rerank. Images are
not tokenised; their parts are counted for `hasImage`.

Lifecycle, in order:

1. **Body-driven** requests (path in `enableOnPathSuffix`) are measured in
   the body callback, after the model rewrite, and the whole context is
   written once. Multipart is never measured.
2. **Fallback re-entry** (internal redirect): filter state does not survive
   the redirect, so the body is measured again whenever it is buffered on
   that pass -- the
   existing length-only pass (Content-Length dropped), or, new, a pass with
   an intact Content-Length that is within `maxBodyBytes`. Bodies over the
   gate are not measured on either pass, which is also what keeps the
   buffer limit off uploads the first upstream already accepted.
3. **Path-driven** requests are not read by this plugin at all, so they are
   not measured -- unless `bufferPathDriven: true`, which pauses a JSON
   request (path in `enableOnPathSuffix`, known Content-Length within the
   gate) and measures it; nothing is rewritten, Content-Length stays. Off by
   default: it adds a body copy to a path that had none.

**Cost.** The vocabulary is static data in the module (`tokenizer/flatbpe`):
the ranks as sorted tables and the pre-tokeniser as a scanner, no map to
build and no regex to compile. "Loading" it is under a microsecond and 16
bytes of heap, measured natively, against ~420 ms and ~75 MB per VM with the
map-based loader this replaces -- so a VM rebuild costs nothing, and whether
the load happens at configure time or on the first request no longer
matters (it is still done at configure, so an encoder that cannot be built
is reported there). An unknown `encoding` name never gets that far and is
never an error: it turns estimation off with a warning, since a vocabulary
name must not keep this VM -- routing included -- from loading. The encode
itself is 3.3x faster natively than the map-based one (202 µs vs 672 µs for
a 5.8 KB text, 16 allocations vs 7,829), and in V8 it runs at ~8.6x the
native time (measured on a wasip1 build under Node 22: 52 ms for 64 KiB of
mixed prose, against 6 ms natively) -- so a typical chat prompt of a few KiB
costs a few ms of Envoy worker time per request, and a 4 MiB text (about a
million tokens, the tokenizer's `MaxTextBytes` cap) on the order of a
second. That is the same count gpustack-token-usage takes by default at
report time; here it is on the latency path, which is what `maxBodyBytes`
and the off switch are for. Text past `tokenizer.MaxTextBytes` (4 MiB) is
**not counted** -- a prefix count would be a lower bound, which a
`contextTokens` max rule cannot use -- so 4 MiB is also the cost ceiling per
request. So is a single pre-token piece over 1 KiB (one run of letters,
whose merge loop is quadratic in the piece): refused, request not measured.
`tokenEstimation.maxBodyBytes` is
**optional and unset by default**: this plugin reads the body of every
body-driven request anyway, so a default gate would only exclude requests
nobody asked to exclude. Set it where long prompts are rare and worker time
matters more than routing them, or to keep multimodal bodies (mostly base64
image) out of the encoder -- the images themselves are never tokenised, only
counted, so this bounds the text, not the payload; a body over it is "not
measured", so a `contextTokens` / `hasImage` group cannot route it. For the
two paths where measurement itself triggers the buffering (path-driven
opt-in, fallback re-entry) a known Content-Length is required and must stay
within this plugin's own `maxBodyBytes` as well, so a measurement never
turns into a 413.

`ratio` is the per-deployment calibration against the served model's own
vocabulary (see gpustack-lb's README for how to measure it from
token-usage's `estimated_input_token` vs upstream `input_token`).

The same callback publishes `bodyModel`, which lets the finisher skip its
own body copy when its rewrite would change nothing (JSON only; never on a
fallback pass, and only when the router read the same field the finisher
would rewrite). Together with the measurement moving here, the **routing**
filters read a request body at most twice (router, finisher-when-rewriting)
instead of three times; `gpustack-token-usage` keeps a copy of its own (it
extracts model, stream options and its own estimate text), so a deployment
with it still holds two or three per multimodal request -- see gpustack-lb's
*Body copies and capacity planning* for the budget.

**Control-plane rendering (gpustack).** The router CR is deployment-level
(`defaultConfig` only, no matchRules), and gpustack renders **no**
`tokenEstimation` block unless the operator sets one in
`gateway_plugin.gpustack-generic-proxy-router.config` -- the plugin's default
(on, o200k_base, ratio 1.0) is what a route with a `contextTokens` /
`hasImage` group gets out of the box. The block exists to tune (`encoding` /
`ratio` / `maxBodyBytes` / `bufferPathDriven`) or to turn measurement off
(`tokenEstimation: null`, rendered as `null`). Nothing per-route: which
requests are measured follows `enableOnPathSuffix`, which gpustack already
renders.

### Memory considerations

Memory cost depends on which branch handles the request:

- **Path-driven hit**: ~0 buffered body. The body streams through envoy
  without ever being read or copied into wasm. Large multipart uploads
  (Whisper audio, image edits) cost nothing extra here.
- **Body-driven** (and **path-driven miss** → fall-through): body is
  fully buffered. Peak memory per concurrent request is roughly
  **2× `maxBodyBytes`** (envoy holds one copy in its decoder buffer, the
  wasm linear memory holds another when the callback reads it out).

On top of the body copies comes the estimation vocabulary, which every VM
now carries because measurement is on by default: with the flat tables
(`tokenizer/flatbpe`) it is ~3 MB of static data in the module, copied into
each VM's linear memory at instantiation by the runtime and never touched
again -- nothing on the Go heap, nothing to load, nothing to reload on a
rebuild. (The map-based loader this replaced cost ~65 MB of heap per worker
VM.) See gpustack-lb's README for the worker math across plugins.

Defaults:

- `maxBodyBytes`: 100 MiB
- `tokenEstimation`: on (`o200k_base`, `ratio` 1.0); off with `tokenEstimation: null` or `encoding: null`
- `tokenEstimation.maxBodyBytes`: unset (a request is not measured past the tokenizer's 4 MiB text cap or with a pre-token piece over 1 KiB)
- `tokenEstimation.bufferPathDriven`: false
- VM rebuild threshold: 200 MiB (`WithRebuildMaxMemBytes`)

Recommended tuning for **body-driven** workloads (path-driven is unaffected):

| Workload | Recommended `maxBodyBytes` |
| --- | --- |
| Chat-only (`/v1/chat/completions`, embeddings) | 1–4 MiB |
| Mixed (chat + small image gen) | 16–32 MiB |
| Whisper transcription / image editing (multipart with media) | 64–100 MiB |
| Default catch-all | 100 MiB |

A request whose body exceeds `maxBodyBytes` gets HTTP 413 (Payload Too
Large) from envoy before this plugin even runs — so tighter is generally
safer. If you don't deploy any multipart upload routes through this
plugin, drop the limit aggressively.

Sizing example: at 25 MiB Whisper audio uploads with 50 concurrent
in-flight requests, peak per pod ≈ `25 × 2 × 50` = ~2.5 GiB just for
in-flight wasm+envoy buffers. Make sure your envoy/wasm pod memory
request matches this ceiling.

## Naming the instance: `/model/proxy/{route-id}-{target}/...`

With `aliasRegex`, the path-driven alias accepts a second spelling, with
which the client names the target for an ordinary request:

```yaml
aliasRegex: '^(?P<route>[^/]+?)(?:-(?P<target>[0-9]+|provider-[0-9]+))?$'
```

```text
/model/proxy/2-7/v1/chat/completions          instance 7 of route 2
/model/proxy/2-provider-5/v1/chat/completions provider 5 of route 2
```

The regex is matched whole against the `{id}` segment. Its `route` group
is looked up in `aliasNameMapping` exactly as a plain alias is; an optional
`target` group is the instance or provider the client names within that
route. Without `aliasRegex`, `{id}` is the alias — the behaviour before the
option existed.

- **The route group is lazy on purpose.** A suffix that is not a target
  shape is absorbed, so `qwen-alias` stays one alias and
  `/model/proxy/qwen-alias-7/...` is alias `qwen-alias`, instance 7. The
  flip side: `2-blue` (not a target shape) is looked up as the alias
  `2-blue`, misses, and falls through to the body's `model` — with a WARN
  in the log.
- The path outranks the body's `model`, and is rewritten to the canonical
  form.
- The target goes to `gpustack-lb` as a **select-mode** pin: the instance
  is honoured, but the request still goes through the in-flight reserve,
  so naming an instance is not a way around `maxRunningRequests` (full
  means 429, not a move to another instance). A target that is not a
  candidate of the route is a `404` with `x-gpustack-lb-reject: pin_miss`.
- The pin is restored on an internal-redirect re-entry, so a retry lands
  on the named instance again.

### `targetPatterns`

What a target is, and which cluster service names realise it, is
configuration. A rule is a **pair of regexes whose capture groups
correspond by position**:

```yaml
targetPatterns:            # unset: exactly these two
  - target: '^(\d+)$'
    cluster: 'model-\d+-(\d+)'
  - target: '^provider-(\d+)$'
    cluster: 'provider-(\d+)'
```

```text
target "2"            ->  the candidate whose service name is model-<model>-2
service name model-42-2  ->  the target "2", written into the wrapped ID
target "provider-5"   ->  the candidate whose service name is provider-5
```

- What is **outside** a group is a regex and takes no part in the mapping
  (`model-\d+-`: any model). What is **inside** a group is the mapped
  value, and the n-th group of `target` is the n-th group of `cluster`.
- Both plugins read a rule the same way, through one function: a service
  name is matched against `cluster`, its groups are interleaved into
  `target`'s literals, and the result is the target. The router does it
  for the cluster that served a create (the target goes into the ID), the
  LB for every candidate (the result is compared with the pin). Nothing is
  substituted into a pattern, so no pattern can be wider than the target
  it was built for.
- The two plugins must carry the same list — otherwise every wrapped ID is
  a pin miss. A custom list replaces the defaults rather than adding to
  them.
- Both sides are matched as a whole. The group counts must be equal, and
  for the target to be rebuildable `target` must be a plain sequence of
  literals and capture groups (`^provider-(\d+)$`); anything else, and
  the older `$n` template spelling, is rejected at load time. A target
  must not contain `_` (the ID's divider); hyphens are fine, the ID splits
  on the first one.
- **The `target` regexes of a list must not overlap.** A target is claimed
  by the *first* rule whose `target` matches it, so a target two rules
  claim would be wrapped by one rule and matched by another. The same
  regex twice is rejected at load time; any other overlap makes the router
  leave the ID native rather than wrap it for the wrong owner.

## Self-routing video job IDs

An asynchronous job's native ID only exists on the instance that created
it, and the OpenAI SDK's follow-up calls (`videos.retrieve`,
`videos.download_content`, `videos.delete`) carry nothing but that ID — no
model, no custom header. So this plugin makes the ID self-describing when
the create response passes through, and routes the follow-ups by it:

```text
gpustack_<route-id>-<instance-id>_<native-id>      gpustack_2-7_video_abc
gpustack_<route-id>-provider-<id>_<native-id>      gpustack_2-provider-5_video_abc
```

Underscore separates the three fields; hyphen joins the parts inside the
target field. **The route id is what names the model** — the same key
`/model/proxy/{id}` resolves through `aliasNameMapping`, which the video
branch reuses — and what follows it names the target within that route, in
the spelling of the GPUStack cluster (`model-<model>-<instance>` /
`provider-<id>`). The literal `provider-` is what tells the two target kinds
apart, so there is no kind field.

```yaml
aliasNameMapping:
  "2": "sora"
videoRegexes:
  - regex: '^/v1/videos/gpustack_(?P<target>[^_]+)_(?P<origin>[^/]+)$'
    path:   '/v1/videos/{origin}'
  - regex: '^/v1/videos/gpustack_(?P<target>[^_]+)_(?P<origin>[^/]+)/content$'
    path:   '/v1/videos/{origin}/content'
videoIdRewriteOnRouteNamePrefix:
  - "ai-route-route-"
```

Both fields are **deployment-level** and belong in `defaultConfig`, next to
`aliasNameMapping`: nothing in them is per-route (the regexes match a fixed
prefix, the route-name prefixes are the deployment's naming convention), so
there is nothing a `matchRules` entry could usefully narrow. Which routes take
part is decided by the data: a route is a video route when its id is a key of
`aliasNameMapping` and its name carries the configured prefix. With both
fields absent the video branch never runs and the plugin behaves exactly as
before. A partial configuration fails `parseConfig`: `videoRegexes` without
the prefix list, or the prefix list without `videoRegexes`; a `regex` missing
one of the two named groups; a `path` with an unknown `{placeholder}`.
`aliasNameMapping` is **not** required — it starts out empty on a fresh
gateway and is filled per route, so requiring it would make the factory
defaults a config error on a new install; a follow-up whose route is not
mapped is answered `404` at request time instead. The half-open state would hand clients an ID that
cannot be polled, with nothing in the log to say why.

Write `origin` as `[^/]+`, not `.+`: a native ID never contains `/`, and
`.+` would let the first rule swallow `.../content` and make the second one
unreachable.

| Request | What happens |
| --- | --- |
| `POST /v1/videos` | Ordinary body-driven (the model is in the body). Additionally marked as a create, and taken out of every replay path — see below. Response: top-level `id` wrapped. |
| `GET /v1/videos/gpustack_2-7_<id>` | target `2-7` → route `2` → `aliasNameMapping["2"]` → `x-higress-llm-model`; `:path` rewritten to `/v1/videos/<id>` (query preserved); pin `7` published for `gpustack-lb`. Response: `id` wrapped again. |
| `GET /v1/videos/gpustack_2-provider-5_<id>` | Same, with pin `provider-5`. |
| `GET /model/proxy/2/v1/videos/gpustack_2-7_<id>` | The path-driven alias prefix (`prefix` + one segment) is stripped before the regexes match, so one regex set serves both spellings. The alias is dropped, not resolved: the ID's route id decides the model. Upstream path: `/v1/videos/<id>`. |
| `DELETE /v1/videos/gpustack_2-7_<id>` | Same as the status request. |
| `GET /v1/videos/gpustack_2-7_<id>/content` | Same; the response (a byte stream) is never buffered. |
| `POST /v1/videos/sync` | Not touched: an ordinary model request with a binary response. |

**Why the model is resolved here.** The route match and `gpustack-ext-auth`
both need `x-higress-llm-model`, and this plugin is the first filter of the
chain (AUTHN/900): the header it writes is what the model route is
re-matched against. `gpustack-lb` (AUTHN/340) sits after the route match
and cannot supply it. A follow-up whose route id is not in
`aliasNameMapping` (route deleted, or an ID that was never ours) is answered
`404` on the spot — without the model it could not be matched to a model
route at all. The target must be `<digits>` or `provider-<digits>`; anything
else is not treated as a self-routing ID.

**Why the pin is filter state, not a header.** `gpustack-lb`'s finisher
reads `gpustack_video_pin` ([wire](../gpustack-lb/wire/wire.go), just the
target) and routes to the named candidate without re-selecting; see that
plugin's README. A request header would be forgeable, and a forged pin would
let a caller pick its own instance on every LB route.

**Response rewrite is gated on `route_name`.** The wrap happens only when
all of these hold: the request was a create or a self-routing follow-up,
the response is from upstream, 2xx, `application/json`, **and** Envoy's
`route_name` (after the last `/`, so a namespace qualifier is ignored)
starts with one of `videoIdRewriteOnRouteNamePrefix` — the digits that
follow are the route id (`ai-route-route-12.internal` → `12`). Only the
top-level string `id` is replaced; an error envelope or a body without one is
left as is. For a create the target comes from the `cluster_name` that served
the request (`model-<model>-<instance>.static` → `<instance>`,
`provider-<id>.static` → `provider-<id>`, the naming contract token-usage
already depends on); the model in that name is deliberately not carried, a
route id and a model id are different numbers. An unrecognised cluster
leaves the response untouched. At most 16 MiB of a response is buffered, and
only for requests that passed every gate. When a response is armed for
rewriting, its `Content-Length` is removed in the response-header phase:
Envoy does not refresh it when a wasm filter swaps the body, so the wrapped
body would reach the client truncated to the native length (measured), and
by the body phase the header is already on the wire. The response is then
framed chunked.

**Cascade (edge → cluster).** The cluster gateway wraps first
(`gpustack_2-7_…`); the edge sees a `provider-*` cluster and wraps again
(`gpustack_9-provider-5_gpustack_2-7_…`). The edge resolves the outer route
id to the remote cluster and forwards the path with only its own prefix
removed; the serving gateway strips the inner one. No gateway needs to know
another cluster's routes or instances.

**A create is never replayed.** An async create that reached the engine
may already have produced a job; a second attempt would submit it twice.
So a create gets `x-envoy-max-retries: 0` and loses `x-envoy-retry-on`,
`x-envoy-retry-grpc-on` and `x-envoy-hedge-on-per-try-timeout`; a
re-entry pass (one carrying `x-higress-fallback-from`) of a create is
answered `502` here instead of being re-selected; and `gpustack-ai-proxy`
skips token failover and `retryOnFailure` for video operations. The cost is
deliberate: a create whose response was lost is reported as a failure.

**A create is recognised early, and a re-entry is recognised by its original
path.** `POST /v1/videos`, `/v1/videos/` and `/model/proxy/{id}/v1/videos`
are all armed as creates before any early return (alias hit, body not
capable, suffix miss), with the alias prefix and trailing slash normalised
away so the request reaches the body-driven branch and the route's path
match. On a redirect re-entry the live `:path` is already the upstream-facing
one (native ID, possibly a provider base path prepended by ai-proxy), so it
cannot tell a create from anything else: the first pass therefore leaves the
client's original path in `x-gpustack-video-path`, which Envoy replays on the
redirect. A create is answered 502 from it; a pinned follow-up is routed
again from it, restoring the pin so the retry reaches the owner. The header
is cleared on every first pass, so a client-seeded value never acts as one,
and its value is only ever re-run through `videoRegexes` and
`aliasNameMapping`, never trusted on its own.

**Prerequisites on the controller side.**

- `/v1/videos` and `/v1/videos/sync` must be in the route's
  `enableOnPathSuffix`; the create's model comes from the body.
- The model ingress must match `/v1/videos` and `/v1/videos/*` together
  with the model header — the follow-up path is rewritten before the
  route match, so either spelling matches.
- The follow-up needs an LB route: `gpustack-lb` can only pin to a
  candidate it was given. On a route without `candidates` the pin is
  ignored and the request goes wherever `weighted_clusters` sends it.
- Only `GET` and `DELETE` are routed through `videoRegexes`. Any other
  method on such a path is passed on untouched.

### Scope and assumptions

- **Provider credentials.** The ID names a provider, not the token a job
  was created under. The assumption is that every `apiTokens` entry of a
  provider that serves video can access the provider's jobs -- tokens of
  one account -- so `gpustack-ai-proxy` may pick any of them for a
  follow-up. Tokens of different accounts behind one provider is not a
  supported configuration.
- **A gateway in front.** Wrapping IDs is for the gateway that owns the
  GPUStack routes, once. An entry point in front of it (a load balancer,
  a plain ingress, a Higress without `videoRegexes`) must only forward:
  it neither wraps nor leaves the replay marker (`x-gpustack-video-path`),
  so nothing of this plugin's state reaches the GPUStack gateway from
  outside. Chaining two gateways that **both** wrap IDs is not a supported
  topology -- the inner one would read the outer one's marker on a retry.
