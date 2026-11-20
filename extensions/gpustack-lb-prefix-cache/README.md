# gpustack-lb-prefix-cache

A **capability plugin** of the LB framework: it prefers the instance that most
likely already holds the request's prompt prefix in its KV cache.

```text
340  gpustack-lb (mode: context)   publishes the candidate set
336  session-affinity              session stickiness (when deployed)
331  this plugin                   prompt -> block hashes -> per-VM LRU -> one opinion
325  gpustack-lb (mode: finisher)  L1-normalises + weighted sum -> picks a candidate
```

Design reference: `docs/kthena-routing-cache-plugin-integration.md` §4.2/§4.5.

## How it scores

The prompt is cut into `blockSize`-byte blocks and each block is hashed
together with the previous block's hash (`xxhash(decimal(prev) ++ block)`,
seeded with the model name). Every hash therefore encodes all earlier blocks:
a hit at position *i* proves the first *i+1* blocks match, so matching starts
at the **last** hash and stops at the first hit.

A candidate's score is `matchedBlocks / totalBlocks` (0..1), and only
candidates with a hit appear in the entry. No L1 normalisation is done here —
the finisher normalises every entry uniformly.

The cache is a per-VM LRU of `(candidate, hash)` entries, capacity 50000. It is
fed on the **stream-done path** from the candidate the finisher picked, which
the finisher publishes as the `gpustack_lb_chosen` property. That is the only
cross-plugin channel this plugin uses; it never reads the body, shared data or
Redis on the response path.

Because the cache is per VM, it only learns from this worker's traffic. Being
wrong costs a missed hint, never a misroute: a miss abstains from voting.

## Configuration

```yaml
config:
  enabled: true     # defaults to true; the control plane publishes an inert false
  blockSize: 64     # bytes per block
  weight: 1         # vote multiplier, defaults to 1
```

| Field | Default | Description |
| --- | --- | --- |
| `enabled` | `true` | Per-route switch. matchRules inherit `defaultConfig` when silent |
| `blockSize` | `64` | Bytes per hash block. **Byte** granularity, unlike kv-cache-aware's tokens |
| `weight` | `1` | Vote multiplier in the weighted sum. `<= 0` is treated as 1 |
| `maxBlocksToMatch` | `128` | Prompts longer than this are scored on their first blocks only |
| `enableOnPathSuffix` | `/chat/completions`, `/completions`, `/responses`, `/messages` | Path gate for the body read; `["*"]` disables the gate |
| `maxBodyBytes` | `104857600` | Body buffer limit; keep it equal to gpustack-lb's |

Only JSON bodies are read (`application/json`, parameters allowed) and only on
the gated paths: reading a body means stopping header iteration and buffering
it into wasm memory, so non-inference endpoints on the same ingress must not
pay for it. Multipart endpoints are passed through. Weighted routes are skipped
because the finisher ignores scoring opinions there.

## Limitations

* The prefix is the **client-visible prompt text** (completions `prompt`, chat
  `messages` rendered as ChatML, responses `input`), not the engine's exact
  tokenized template. Requests with the same prefix produce the same bytes,
  which is all a prefix hint needs.
* The cache is per wasm VM (one per Envoy worker thread), so with several
  replicas each learns independently. Use kv-cache-aware when a deployment-wide
  view is required.
