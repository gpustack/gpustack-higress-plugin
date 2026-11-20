# gpustack-lb-kv-cache-aware

A **capability plugin** of the LB framework: it prefers the instance whose
engine already holds the longest prefix of the request in its KV cache.

```text
340  gpustack-lb (mode: context)   publishes the candidate set
332  this plugin                   /tokenize -> block hashes -> Redis index -> opinion
325  gpustack-lb (mode: finisher)  weighted sum -> picks a candidate
```

This is the **read** half of the KV index. Its writer is the worker's
`gpustack/worker/kv_event_collector.py`, which subscribes to the engines' KV
events and writes:

```text
gpustack:kv:block:{model}@{standardized_hash}   field = model-<mid>-<iid>, value = started_at
```

Design reference: `docs/kthena-routing-cache-plugin-integration.md`

## How it scores

1. Chat requests forward their **original `messages`** to `/tokenize` with
   `add_generation_prompt: true`, so the engine applies the model's own chat
   template. Completion requests send `prompt`. The call targets the first
   `kind: instance` candidate (a provider candidate usually has no
   `/tokenize`), and happens **before** selection because scoring influences it.
2. Tokens are split into `blockSize` blocks and each block is hashed exactly as
   the collector does: `sha256(big-endian uint32 ids)[:8] & 0x7FFF...`.
3. One Redis `EVAL` reads every `gpustack:kv:block:*` key (one round trip).
4. A candidate scores `matchedBlocks / totalBlocks`, where matching is
   **contiguous from the first block**: the standardized hashes are independent
   per block, so a later block alone proves nothing about the earlier ones.
   Only hits appear in the entry; the finisher L1-normalises.

Every failure — non-JSON body, tokenizer error, malformed reply, Redis down —
**abstains** (no entry). The route stays up and the other entries decide.

## Configuration

```yaml
defaultConfig:            # rendered from --redis-url
  redis:
    service_name: gpustack-redis.static
    service_port: 80

config:
  enabled: true
  blockSize: 16
  weight: 1
```

| Field | Default | Description |
| --- | --- | --- |
| `enabled` | `true` | Per-route switch. Effectively off when no redis block exists |
| `blockSize` | `16` | **Tokens** per block (not bytes — see prefix-cache) |
| `weight` | `1` | Vote multiplier. `<= 0` is treated as 1 |
| `redis.service_name` | none | McpBridge registry of the shared Redis. Required for the scorer to work |
| `redis.service_port` | `80` for `.static`, else `6379` | Listener port of the registry |
| `redis.database` | `0` | Redis database index |
| `redis.timeout` | `1000` | Client timeout (ms) |

The `redis` block belongs to `defaultConfig`; matchRules inherit it. A rule that
set its own block would build its own client, which is supported but pointless
in practice.

## Limitations

* **Standalone Redis.** The lookup script reads many keys in one `EVAL`; the
  collector's key format carries no hash tag, so a Redis Cluster would answer
  `CROSSSLOT`. The scorer then abstains. aistack ships a standalone Redis.
* **No staleness check.** Kthena compares each block's `started_at` with the
  pod's current start time; candidate sets here carry no start time, so a hit
  is trusted until the collector removes it (removal events, TTLs, instance
  teardown). After a restart without a removal event, the instance can be
  over-scored for up to the block-key TTL (24h by default).
* **One model per evaluation.** The tokenizer call targets one candidate's
  model; candidates on other downstream models in the same route are not
  scored (their tokens would differ). Mixed-model routes get a signal for the
  tokenizer's model only.
* The prompt rendered for completion requests comes from the client-visible
  text. Requests with the same prefix still produce the same ids in practice;
  a mismatch costs a missed hint, never a misroute.
* Choose either this scorer or prefix-cache per route: they measure the same
  signal through two hash systems, and enabling both counts it twice.
