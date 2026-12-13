// Package wire is the **cross-binary contract** of the LB plugin framework.
//
// It exists for one reason: the distribution boundary. Capability plugins
// (least-load, session-affinity, and the enterprise prefix plugin) are
// separately compiled, separately shipped wasm binaries, so they cannot share
// a `package main` with the finisher. Hand-mirroring the contract into each
// plugin eventually produces a **silent mismatch** -- the community edition
// adds a field, the enterprise binary does not follow, both keep running, and
// the only symptom is that the wrong candidate gets picked.
//
// So this package holds only what genuinely crosses a binary boundary. The
// shapes of the shared state (health, in-flight) are deliberately left out:
// only gpustack-lb reads and writes those, and publishing them here would just
// invite capability plugins to read shared data directly -- which is what §7.1
// of the design is trying to avoid. Filtering is applied by the publisher, and
// capability plugins should only ever see the already-filtered candidate set.
//
// Design reference: the LB framework design doc §3.1, §4.2, §7.1.
package wire

const (
	// FilterStateCandidates: the publisher writes the filtered candidate set
	// here; capability plugins and the finisher read it.
	FilterStateCandidates = "gpustack_lb_candidates"

	// FilterStateChosen is written by the finisher once selection is done: the
	// value is the **JSON encoding** of the chosen candidate's Key() (a JSON
	// string, not the raw key).
	//
	// The encoding is not cosmetic. Keys of candidates carrying a targetId
	// contain a NUL separator, and a raw property value containing NUL is
	// accepted by the writer but never found by the reader in this host.
	// JSON escapes it as \u0000 and the reader decodes the original back.
	//
	// It exists for capability plugins whose opinion depends on an **outcome**
	// rather than on the request: prefix-cache can only record "this instance
	// now holds these blocks" after the finisher has picked one, and the
	// finisher runs later in the chain. A per-request property is the channel
	// the candidate set and the rankings already use, so the mechanism is the
	// same one -- only the direction is new.
	//
	// The finisher writes it after every selection, weighted or scored; a
	// capability plugin that finds it empty simply has nothing to record.
	FilterStateChosen = "gpustack_lb_chosen"

	// FilterStateRanks is the opinion channel shared by **all** capability
	// plugins -- each one appends its own entry to this array.
	//
	// Sharing one key is safe: the filter chain for a single request runs
	// **serially** on one worker thread, so two capability plugins never
	// read-modify-write concurrently. (Contention only exists in shared data,
	// which is cross-request.)
	//
	// Array order does not matter -- the finisher combines the entries by
	// weighted sum, which is order-insensitive.
	FilterStateRanks = "gpustack_lb_ranks"

	KindInstance = "instance"
	KindProvider = "provider"

	// FilterStateRequestContext carries request **measurements** that are
	// not derivable from headers at the consumer's position in the chain.
	//
	// The one field today: LengthBytes, the final request-body length. It
	// exists because a decoder filter that rewrites the body makes Envoy
	// drop `Content-Length` (upstream goes chunked), and the rewriting
	// filter is also the only participant that still knows the length
	// afterwards. generic-proxy-router (AUTHN/900) writes it in its body
	// phase; its header-phase pause guarantees the property has landed
	// before any consumer below runs its header callback.
	//
	// Consumers read it with a `Content-Length` fallback, which keeps
	// working on paths the writer never buffered (there, nothing rewrote
	// the body before the consumer, so the header is intact) — the two
	// sources are complementary, with no overlap and no gap.
	FilterStateRequestContext = "gpustack_request_context"
)

// RequestContext is the value stored under FilterStateRequestContext.
type RequestContext struct {
	// LengthBytes is the final request-body length in bytes (post-rewrite
	// when the writer rewrote the body). A POINTER: 0 is a valid length
	// (an empty body) and must stay distinguishable from "unset", which
	// consumers read as "fall back to Content-Length". nil means unset.
	LengthBytes *int64 `json:"lengthBytes,omitempty"`

	// BodyModel is the model name the request body carries AFTER the
	// writer's own processing (JSON bodies only; empty otherwise). It lets
	// the finisher decide whether its rewrite would change anything before
	// it pays for a body copy: `BodyModel == candidate.ModelName` means the
	// rewrite is a no-op and the body need not be buffered at all. Empty
	// means unknown -- the writer did not read the body, or the body was not
	// JSON -- and the finisher buffers as it always did.
	BodyModel string `json:"bodyModel,omitempty"`

	// BodyModelKey is the JSON path BodyModel was read from (the router's
	// `modelKey`). The finisher rewrites the field its OWN `modelKey` names;
	// equal values under different keys prove nothing (router key
	// `routing_model`, finisher key `model`, body `{"routing_model":"a",
	// "model":"b"}`), so it takes the no-rewrite shortcut only when the key
	// matches too. Empty when BodyModel is empty.
	BodyModelKey string `json:"bodyModelKey,omitempty"`

	// EstimatedTokens and HasImage are the request **measurement** behind
	// gpustack-lb's `contextTokens` / `hasImage` group conditions: the BPE
	// token count of the request text (vocabulary and ratio configured on the
	// router) and whether the request carries image parts. Both are pointers
	// because zero tokens and "no image" are real measurements that must
	// match a condition; nil means not measured (not JSON, unrecognised shape,
	// over the router's size gate, encoding failure), which the consumer reads
	// as "the condition does not match" -- fail-open, never a block.
	//
	// Filter state rather than a request header, like the rest of this
	// context: it cannot be forged by the client, never reaches the upstream,
	// and needs no cleanup pass. The price is opacity -- a debugging session
	// reads it from the Envoy filter-state dump, not from a tcpdump.
	EstimatedTokens *int64 `json:"estimatedTokens,omitempty"`
	HasImage        *bool  `json:"hasImage,omitempty"`
}

// FilterStateVideoPin carries a **deterministic instance pin** from the entry
// plugin (generic-proxy-router, AUTHN/900) to the finisher (AUTHN/325).
//
// It exists for follow-up requests of an asynchronous job -- video status,
// content and cancel -- whose native ID only has meaning on the instance that
// created the job. Routing those by model and letting the finisher re-select
// lands them on an instance that has never seen the ID (a 404), and no
// capability-plugin opinion can fix it: a weighted set ignores opinions
// outright, and the finisher's reserve walk moves to the next candidate when
// the owner is full. A pin is not an opinion, it is the answer.
//
// It is filter state rather than a request header for the same reason as the
// request tagging design: a header can be forged by the client, and a forged
// pin would let a caller choose its own instance on every LB route.
//
// It is set with SetProperty in the router's header phase, before the router
// returns, so it is visible to every filter below in the same pass.
const FilterStateVideoPin = "gpustack_video_pin"

// VideoPin is the value stored under FilterStateVideoPin: the target within
// the route, in the spelling of the GPUStack cluster naming contract --
// `7` for instance 7 (service name model-<model>-<instance>, where the model
// is the route's own), `provider-5` for provider 5 (service name
// provider-<id>). The port and the full Envoy cluster name are taken from the
// matched candidate, never guessed. targetPatterns (target.go) say which
// service names a target stands for, in both directions.
type VideoPin struct {
	Target string `json:"target"`
	// Mode says what the pin is for, which decides how much of the finisher
	// still applies. Empty means PinModeJob (the pin predates the field).
	Mode string `json:"mode,omitempty"`
}

// PinModeJob: the request is a follow-up of a job that lives on exactly
// this target (video status / content / cancel). Nothing is selected and
// nothing is reserved -- moving to another instance is a guaranteed 404,
// and a poll takes no capacity worth capping.
const PinModeJob = "job"

// PinModeSelect: the CLIENT named the target for an ordinary request
// (/model/proxy/{route}-{instance}/...). The instance is honoured, but the
// request is still new work: it goes through the in-flight check-and-reserve
// like any other, so naming an instance is not a way around
// maxRunningRequests. Full means 429 (rejectCap), not a move to another
// instance.
const PinModeSelect = "select"

// Candidate is one candidate instance published to downstream plugins.
type Candidate struct {
	Cluster string `json:"cluster"`

	// Weight is a pointer because **the presence of the field is itself the
	// mode switch**:
	//
	//	weight present -> weighted dice roll, all scoring opinions ignored
	//	                  (this route carries a business traffic split)
	//	weight absent  -> capability plugins score, weighted sum decides
	//
	// A pointer rather than "treat 0 as absent", because weight: 0 is
	// meaningful -- when a canary is dialled down to 0% the candidate is still
	// in the set (healthy, usable), its share is just zero.
	//
	// A capability plugin that sees any non-nil Weight should **exit early**:
	// scoring across different models silently breaks the business split
	// (§4.2).
	Weight *int64 `json:"weight,omitempty"`

	// ModelName is the **already-resolved** rewrite target: the publisher
	// looks up the modelMappers group for this candidate's TargetID, resolves
	// it against the model name the client sent (the x-higress-llm-model
	// header), and fills it in here. Empty means no rewrite (by-pass).
	ModelName string `json:"modelName,omitempty"`

	// TargetID is the ModelRouteTarget this candidate belongs to. It is **part
	// of the candidate's identity**, not just a lookup for the publisher's
	// mapping table -- see Key.
	TargetID string `json:"targetId,omitempty"`

	Kind string `json:"kind"`

	// MaxRunningRequests is this candidate's concurrency cap, published so the
	// finisher can enforce it **at selection time** with an atomic
	// check-and-reserve against the store (see gpustack-lb's store.Reserve).
	//
	// 0 means unlimited. It rides on the wire because the finisher reads the
	// candidate set from filter state and has no other way to know the cap;
	// capability plugins must ignore it -- ranking sees Inflight and Penalty
	// already, and a plugin re-filtering by this number would re-introduce the
	// soft-cap overshoot the reserve exists to close.
	MaxRunningRequests int64 `json:"maxRunningRequests,omitempty"`

	// Inflight and Penalty are published separately rather than pre-combined
	// into one load scalar: there is more than one consumer and they each want
	// something different. Capability plugins read load **from here** -- do not
	// go read shared data directly, the publisher has already applied the
	// filters and computed the penalty.
	Inflight int64   `json:"inflight"`
	Penalty  float64 `json:"penalty"`

	// Probation: this candidate was just released from a cooldown and its
	// penalty has not fully decayed yet.
	Probation bool `json:"probation,omitempty"`

	// Fallback marks a **fallback-tier** candidate: it is excluded from
	// normal selection entirely (a fallback target must not take a share
	// of healthy traffic) and enters the published set only when a
	// re-selection pass has exhausted the main tier — the strict-tier
	// counterpart of the legacy fallback path, where the fallback
	// destination only ever saw failed traffic.
	//
	// The controller marks candidates whose ModelRouteTarget declares
	// fallback status codes. Capability plugins should treat a fallback
	// candidate like any other once it appears in the set: it is only in
	// the set when it is legitimately selectable.
	Fallback bool `json:"fallback,omitempty"`
}

// candidateKeySep separates the two halves of Key.
//
// NUL is chosen because it **cannot occur in either half**: Envoy cluster names
// are built from a port, a subset and a DNS host, and a targetId comes from a
// JSON config field that gpustack populates with a ModelRouteTarget id. That is
// what makes Key injective -- with a printable separator, a cluster whose name
// happened to contain it would collide with a different (cluster, targetId)
// pair, and the symptom would be two candidates silently sharing one score.
const candidateKeySep = "\x00"

// Key is the candidate's identity, and **the key used in RankEntry.Scores**.
//
// It is not the cluster name. gpustack supports several model names on one
// route backed by the **same cluster**, distinguished only by targetId -- and
// since the rewrite target is resolved per targetId, those candidates have
// different ModelName values while sharing a cluster. Keying scores by cluster
// alone made them indistinguishable to every capability plugin, with three
// compounding effects:
//
//   - the later candidate **overwrote** the earlier one in the scores map, so
//     the map had fewer entries than the candidate set;
//   - it still **consumed a rank slot**, pushing every subsequent candidate one
//     step down the decay curve, which distorted the whole set rather than just
//     the pair;
//   - the finisher's L1 sum iterates over *candidates*, so the shared score was
//     **counted twice**, giving the duplicated cluster double the aggregate
//     vote.
//
// And because the two then tied exactly, the finisher's tie-break picked
// between them at random -- so a sticky session flipped its model rewrite from
// request to request, which is precisely the opposite of what the affinity
// plugin exists to do.
//
// Shared state is keyed on both dimensions, deliberately split:
//
//   - **passive health** is keyed by cluster alone -- it describes the
//     physical backend, and candidates sharing a cluster genuinely share one;
//   - **in-flight counts** are keyed by this function -- maxRunningRequests
//     is configured per target (per provider / per model-route-target), so
//     the concurrency budget must not be merged across targets that happen
//     to share a cluster. Two provider targets pointing at the same DNS
//     cluster each get their own budget, exactly as configured.
//
// Only *scoring* identity needed splitting beyond that; see gpustack-lb's
// store.go for the key layout.
//
// ⚠️ Every capability plugin must key its Scores map with this function,
// including separately shipped ones. A plugin still keying by cluster does not
// fail loudly -- it just silently reverts to the behaviour above.
func (c Candidate) Key() string {
	if c.TargetID == "" {
		return c.Cluster
	}
	return c.Cluster + candidateKeySep + c.TargetID
}

// CandidateSet is the value stored under FilterStateCandidates.
//
// There is no selection field: which criterion applies is decided by whether
// the candidates themselves carry a weight. One fact should not have two
// representations, or the two will disagree.
type CandidateSet struct {
	Candidates []Candidate `json:"candidates"`
}

// RankEntry is one capability plugin's opinion, appended to the
// FilterStateRanks array.
//
// Opinions combine by **weighted sum** (the llm-d scorer model), not by a
// first-match fallback chain: the finisher L1-normalises each entry and
// accumulates the weighted contributions, then takes the highest total.
//
//	total(c) = Σ_entry ( Weight_entry × Scores_entry[c] / Σ_c' Scores_entry[c'] )
//
// Three hard requirements on capability plugins follow from that:
//
//  1. **Scores must be non-negative.** L1 normalisation is meaningless over
//     negative values. The finisher treats negatives as zero, but that is a
//     guard rail, not the contract.
//  2. **The "shape" of the scores carries meaning, not just their ordering.**
//     Under a first-match chain only the argmax mattered, so any strictly
//     decreasing transform was equivalent. Under a weighted sum, how
//     **spread out** the scores are decides how concentrated this entry's
//     vote is. Candidates that are close together should vote evenly (near
//     neutral); only genuinely far-apart candidates should vote sharply.
//  3. **Do not L1-normalise yourself.** The finisher does it uniformly -- that
//     way a plugin that normalises badly (especially a separately shipped
//     enterprise one) cannot dominate the other entries just by writing large
//     numbers.
//
// Scoring only a **subset** of the candidate set is legal: candidates absent
// from the map score 0 in this entry. Prefix affinity is exactly that shape --
// only instances that already have the prefix cached should score.
//
// **Scores is keyed by Candidate.Key(), not by Cluster.** Two candidates can
// share a cluster and differ only in targetId; see the Key doc for what keying
// by cluster silently did to the arithmetic.
//
// Name is only used for troubleshooting logs; it takes no part in the maths.
type RankEntry struct {
	Name string `json:"name"`

	// Weight is this entry's vote multiplier, **published by the plugin
	// itself** rather than configured on the finisher.
	//
	// This is one deliberate divergence from llm-d, motivated by the
	// distribution boundary: the enterprise prefix plugin is compiled and
	// shipped separately, so the finisher cannot possibly know in advance what
	// weight to give a plugin it has never seen. Letting the plugin carry its
	// own weight keeps "install a new capability plugin" equal to "install one
	// CR", with no change on the finisher side.
	//
	// Absent or <= 0 is treated as 1. Zero is not a meaningful value -- "do
	// not participate" belongs in the plugin's own enabled switch, or in
	// simply not publishing an entry -- so this is a bare float64 rather than
	// a pointer (§9 rule 5: no pointer needed when the zero value and "unset"
	// mean the same thing).
	Weight float64 `json:"weight,omitempty"`

	Scores map[string]float64 `json:"scores"`
}
