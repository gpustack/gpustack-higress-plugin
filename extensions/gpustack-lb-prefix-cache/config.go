package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
)

// defaultEnabled: installing the CR means the operator wants the scorer, and
// the control plane publishes an explicit `enabled: false` as the inert
// default for routes without a policy. The compiled-in default only matters
// for a hand-written config that omits the field.
const defaultEnabled = true

// defaultWeight is this entry's vote multiplier.
const defaultWeight = 1.0

// defaultBlockSize is Kthena's default. It is a **byte** granularity, the
// counterpart of kv-cache-aware's token granularity; the two numbers are not
// interchangeable (design §4.5).
const defaultBlockSize = 64

// defaultMaxBlocksToMatch bounds the per-request cost: longer prompts are
// scored on their first blocks only.
const defaultMaxBlocksToMatch = 128

// defaultMaxHashCacheSize is Kthena's cache capacity.
const defaultMaxHashCacheSize = 50000

// defaultMaxBodyBytes mirrors gpustack-lb's limit. This plugin stops iteration
// before the finisher raises it, so it has to raise the same value itself.
const defaultMaxBodyBytes uint32 = 100 * 1024 * 1024

// defaultPathSuffixes gates the body read to the text-generation endpoints.
//
// Every body read means stopping header iteration and buffering the whole body
// into wasm linear memory (see session-affinity's config.go for the same
// rule), so a deployment-wide "any JSON request" gate would turn every JSON
// endpoint on the ingress -- including non-inference ones -- into a 100 MiB
// buffer. Suffix matching is what the rest of the LB family uses.
func defaultPathSuffixes() []string {
	return []string{"/chat/completions", "/completions", "/responses", "/messages"}
}

type Config struct {
	// enabled is a pointer so matchRules inherit defaultConfig: nil means
	// "unset" and falls back to the global value, then to the default.
	enabled *bool

	// weight is this entry's vote multiplier in the finisher's weighted sum.
	weight float64

	// blockSize is bytes per hash block; maxBlocksToMatch caps the chain.
	blockSize        int
	maxBlocksToMatch int

	// enableOnPathSuffix gates the body read.
	enableOnPathSuffix []string

	// maxBodyBytes is the decoder limit applied before this plugin stops
	// iteration to buffer the body.
	maxBodyBytes uint32
}

// matchPathSuffix is pure so the gate is unit-testable; the caller needs a
// host call to read :path.
func matchPathSuffix(path string, suffixes []string) bool {
	for _, suffix := range suffixes {
		if suffix == "*" || strings.HasSuffix(path, suffix) {
			return true
		}
	}
	return false
}

func (c Config) shouldEnable() bool {
	if c.enabled == nil {
		return defaultEnabled
	}
	return *c.enabled
}

func parseConfig(j gjson.Result, config *Config) error {
	// Reset first: rule_matcher re-runs the parse on the same destination, so
	// anything written by a failed attempt would survive into the retry.
	*config = Config{}

	if e := j.Get("enabled"); e.Exists() && e.Type != gjson.Null {
		if e.Type != gjson.True && e.Type != gjson.False {
			return fmt.Errorf("enabled must be a boolean, got %s", e.Raw)
		}
		v := e.Type == gjson.True
		config.enabled = &v
	}

	config.weight = defaultWeight
	if w := j.Get("weight"); w.Exists() && w.Float() > 0 {
		config.weight = w.Float()
	}

	config.blockSize = defaultBlockSize
	if b := j.Get("blockSize"); b.Exists() && b.Type != gjson.Null {
		v := b.Int()
		if v <= 0 {
			return errors.New("blockSize must be a positive integer")
		}
		config.blockSize = int(v)
	}

	config.maxBlocksToMatch = defaultMaxBlocksToMatch
	if b := j.Get("maxBlocksToMatch"); b.Exists() && b.Type != gjson.Null {
		v := b.Int()
		if v <= 0 {
			return errors.New("maxBlocksToMatch must be a positive integer")
		}
		config.maxBlocksToMatch = int(v)
	}

	config.enableOnPathSuffix = defaultPathSuffixes()
	if suffixes := j.Get("enableOnPathSuffix"); suffixes.Exists() {
		if !suffixes.IsArray() {
			return errors.New("enableOnPathSuffix must be an array")
		}
		config.enableOnPathSuffix = nil
		for _, item := range suffixes.Array() {
			if s := item.String(); s != "" {
				config.enableOnPathSuffix = append(config.enableOnPathSuffix, s)
			}
		}
	}

	config.maxBodyBytes = defaultMaxBodyBytes
	if b := j.Get("maxBodyBytes"); b.Exists() {
		v := b.Int()
		if v <= 0 {
			return errors.New("maxBodyBytes must be a positive integer")
		}
		if v > int64(^uint32(0)) {
			v = int64(^uint32(0))
		}
		config.maxBodyBytes = uint32(v)
	}

	return nil
}

// parseOverrideConfig lets matchRules inherit enabled and weight from
// defaultConfig.
//
// ⚠️ When the global config fails to parse, rule_matcher leaves globalConfig
// zero-valued, which is why enabled is a pointer: a bare bool's zero value
// (false) would silently disable the scorer on every route after an unrelated
// typo.
func parseOverrideConfig(j gjson.Result, global Config, config *Config) error {
	if err := parseConfig(j, config); err != nil {
		return err
	}
	if config.enabled == nil {
		config.enabled = global.enabled
	}
	if !j.Get("weight").Exists() && global.weight > 0 {
		config.weight = global.weight
	}
	if !j.Get("maxBodyBytes").Exists() && global.maxBodyBytes > 0 {
		config.maxBodyBytes = global.maxBodyBytes
	}
	if !j.Get("enableOnPathSuffix").Exists() && len(global.enableOnPathSuffix) > 0 {
		// Copy rather than share the slice header.
		config.enableOnPathSuffix = append([]string(nil), global.enableOnPathSuffix...)
	}
	return nil
}
