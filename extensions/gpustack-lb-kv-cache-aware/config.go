package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
)

const (
	// defaultEnabled mirrors the control plane's inert default: the rule the
	// reconciler writes carries an explicit value, so this only matters for a
	// hand-written config.
	defaultEnabled = true

	// defaultWeight is this entry's vote multiplier.
	defaultWeight = 1.0

	// defaultBlockSize is tokens per block -- vLLM's default block size and
	// Kthena's default. It is a **token** granularity, unlike prefix-cache's
	// bytes.
	defaultBlockSize = 16

	// defaultMaxBodyBytes mirrors gpustack-lb's limit.
	defaultMaxBodyBytes uint32 = 100 * 1024 * 1024

	defaultRedisPort      = 6379
	staticRedisPort       = 80
	maxTCPPort            = 65535
	defaultRedisTimeoutMs = 1000
)

// redisSettings is the parsed `redis` block. Field names follow the rest of
// the Higress plugin ecosystem and are produced by the control plane's
// --redis-url materialisation.
type redisSettings struct {
	ServiceName string
	ServicePort int
	Username    string
	Password    string
	TimeoutMs   int
	Database    int
}

type Config struct {
	enabled *bool
	weight  float64

	// blockSize is tokens per block; tokenizeTimeoutMs bounds the callout.
	blockSize         int
	tokenizeTimeoutMs uint32

	maxBodyBytes uint32

	// client is nil when no usable redis block exists. The scorer is then
	// inert: it cannot read the index, and the control plane strips the rule
	// under the same condition.
	client wrapper.RedisClient
}

func (c Config) shouldEnable() bool {
	if c.enabled == nil {
		return defaultEnabled
	}
	return *c.enabled
}

func parseConfig(j gjson.Result, config *Config) error {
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

	config.tokenizeTimeoutMs = tokenizeTimeoutMs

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

	client, err := buildRedisClient(j)
	if err != nil {
		return err
	}
	config.client = client
	return nil
}

// buildRedisClient mirrors gpustack-lb's store builder: an absent or null
// `redis` means "no client"; a malformed value is an error rather than a
// silent fallback, because a deployment that believes the scorer is active
// while it quietly cannot read the index is worse than a loud config error.
func buildRedisClient(j gjson.Result) (wrapper.RedisClient, error) {
	r := j.Get("redis")
	if r.Exists() && r.Type != gjson.Null && !r.IsObject() {
		return nil, errors.New("redis must be an object")
	}
	if !r.IsObject() {
		return nil, nil
	}
	settings, err := parseRedisSettings(r)
	if err != nil {
		return nil, err
	}
	client := wrapper.NewRedisClusterClient(wrapper.FQDNCluster{
		FQDN: settings.ServiceName,
		Port: int64(settings.ServicePort),
	})
	if err := client.Init(settings.Username, settings.Password, int64(settings.TimeoutMs),
		wrapper.WithDataBase(settings.Database)); err != nil {
		return nil, err
	}
	return client, nil
}

// parseRedisSettings is pure so the validation surface is unit-testable; the
// client construction is the only part that needs a wasm host.
func parseRedisSettings(j gjson.Result) (redisSettings, error) {
	var s redisSettings

	s.ServiceName = j.Get("service_name").String()
	if s.ServiceName == "" {
		return s, errors.New("redis.service_name must not be empty")
	}

	s.ServicePort = int(j.Get("service_port").Int())
	if s.ServicePort < 0 || s.ServicePort > maxTCPPort {
		return s, fmt.Errorf("redis.service_port %d must be in [0, %d]", s.ServicePort, maxTCPPort)
	}
	if s.ServicePort == 0 {
		if strings.HasSuffix(s.ServiceName, ".static") {
			s.ServicePort = staticRedisPort
		} else {
			s.ServicePort = defaultRedisPort
		}
	}

	s.Username = j.Get("username").String()
	s.Password = j.Get("password").String()

	s.TimeoutMs = int(j.Get("timeout").Int())
	if s.TimeoutMs < 0 {
		return s, fmt.Errorf("redis.timeout %d must be >= 0", s.TimeoutMs)
	}
	if s.TimeoutMs == 0 {
		s.TimeoutMs = defaultRedisTimeoutMs
	}

	s.Database = int(j.Get("database").Int())
	if s.Database < 0 {
		return s, fmt.Errorf("redis.database %d must be >= 0", s.Database)
	}

	return s, nil
}

// parseOverrideConfig lets matchRules inherit enabled, weight and -- crucially
// -- the redis client from defaultConfig.
//
// The control plane writes the redis block only into defaultConfig (it is
// deployment-level), so a rule that does not inherit it would have no client
// and silently abstain on every request.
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
	if !j.Get("blockSize").Exists() && global.blockSize > 0 {
		config.blockSize = global.blockSize
	}
	if !j.Get("maxBodyBytes").Exists() && global.maxBodyBytes > 0 {
		config.maxBodyBytes = global.maxBodyBytes
	}
	if config.client == nil && global.client != nil {
		config.client = global.client
	}
	return nil
}
