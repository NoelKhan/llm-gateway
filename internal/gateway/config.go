package gateway

import (
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the gateway's YAML configuration.
type Config struct {
	Listen             string            `yaml:"listen"`
	DB                 string            `yaml:"db"`
	Backends           map[string]string `yaml:"backends"`        // name -> base URL, e.g. http://127.0.0.1:11434
	DefaultBackend     string            `yaml:"default_backend"` // used for models with no route
	DefaultTTFTTimeout time.Duration     `yaml:"default_ttft_timeout"`
	NonStreamTimeout   time.Duration     `yaml:"nonstream_timeout"` // first-byte wait for non-streamed calls, which only answer when done
	Routes             []Route           `yaml:"routes"`
	Breaker            BreakerConfig     `yaml:"breaker"`
	Cache              CacheConfig       `yaml:"cache"`
}

// Route maps a requested model name to an ordered list of targets.
// The first healthy target that produces a first byte in time wins.
type Route struct {
	Model   string   `yaml:"model"`
	Targets []Target `yaml:"targets"`
}

// Target is one backend model a route can send traffic to.
type Target struct {
	Backend     string        `yaml:"backend"`
	Model       string        `yaml:"model"`
	TTFTTimeout time.Duration `yaml:"ttft_timeout"` // time to first byte before falling back
}

// Name identifies a target in metrics, headers and the breaker.
func (t Target) Name() string { return t.Backend + "/" + t.Model }

// BreakerConfig sets when a target's circuit opens and how long it stays open.
type BreakerConfig struct {
	Failures int           `yaml:"failures"`
	Cooldown time.Duration `yaml:"cooldown"`
}

// CacheConfig bounds the exact-match response cache. MaxEntries 0 turns it off.
type CacheConfig struct {
	MaxEntries int           `yaml:"max_entries"`
	TTL        time.Duration `yaml:"ttl"`
	MaxBytes   int           `yaml:"max_bytes"` // largest response body that is cached
}

// LoadConfig reads a YAML file and applies defaults.
func LoadConfig(path string) (Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := yaml.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	if v := os.Getenv("LLM_GATEWAY_OLLAMA_URL"); v != "" {
		if c.Backends == nil {
			c.Backends = map[string]string{}
		}
		c.Backends["ollama"] = v
	}
	if v := os.Getenv("LLM_GATEWAY_LISTEN"); v != "" {
		c.Listen = v
	}
	c.applyDefaults()
	return c, c.Validate()
}

func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8088"
	}
	if c.DB == "" {
		c.DB = ".data/gateway.sqlite"
	}
	if c.DefaultTTFTTimeout == 0 {
		c.DefaultTTFTTimeout = 30 * time.Second
	}
	if c.NonStreamTimeout == 0 {
		c.NonStreamTimeout = 120 * time.Second
	}
	if c.Breaker.Failures == 0 {
		c.Breaker.Failures = 3
	}
	if c.Breaker.Cooldown == 0 {
		c.Breaker.Cooldown = 30 * time.Second
	}
	if c.Cache.TTL == 0 {
		c.Cache.TTL = time.Hour
	}
	if c.Cache.MaxBytes == 0 {
		c.Cache.MaxBytes = 1 << 20
	}
	if c.DefaultBackend == "" && len(c.Backends) == 1 {
		for name := range c.Backends {
			c.DefaultBackend = name
		}
	}
}

// Validate checks that every route points at a known backend.
func (c Config) Validate() error {
	if len(c.Backends) == 0 {
		return fmt.Errorf("config: no backends")
	}
	for name, u := range c.Backends {
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			return fmt.Errorf("config: backend %q: URL %q must start with http:// or https://", name, u)
		}
	}
	if c.DefaultBackend != "" {
		if _, ok := c.Backends[c.DefaultBackend]; !ok {
			return fmt.Errorf("config: default_backend %q is not a backend", c.DefaultBackend)
		}
	}
	seen := map[string]bool{}
	for _, r := range c.Routes {
		if r.Model == "" || len(r.Targets) == 0 {
			return fmt.Errorf("config: route %q needs a model and at least one target", r.Model)
		}
		if seen[r.Model] {
			return fmt.Errorf("config: route %q is defined twice", r.Model)
		}
		seen[r.Model] = true
		for _, t := range r.Targets {
			if _, ok := c.Backends[t.Backend]; !ok {
				return fmt.Errorf("config: route %q: unknown backend %q", r.Model, t.Backend)
			}
			if t.Model == "" {
				return fmt.Errorf("config: route %q: target without a model", r.Model)
			}
		}
	}
	return nil
}

// Resolve returns the targets for a requested model. Unrouted models go
// straight to the default backend under their own name.
func (c Config) Resolve(model string) []Target {
	for _, r := range c.Routes {
		if r.Model == model {
			out := make([]Target, len(r.Targets))
			for i, t := range r.Targets {
				if t.TTFTTimeout == 0 {
					t.TTFTTimeout = c.DefaultTTFTTimeout
				}
				out[i] = t
			}
			return out
		}
	}
	if c.DefaultBackend == "" {
		return nil
	}
	return []Target{{Backend: c.DefaultBackend, Model: model, TTFTTimeout: c.DefaultTTFTTimeout}}
}
