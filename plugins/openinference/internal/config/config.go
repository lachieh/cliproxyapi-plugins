// Package config parses the plugin's section of the CLIProxyAPI config
// (plugins.configs.openinference).
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// DefaultEndpoint is where Arize Phoenix receives OTLP over HTTP out of the box.
const DefaultEndpoint = "http://localhost:6006"

// DefaultProjectName is the Phoenix project spans are recorded in.
const DefaultProjectName = "cliproxyapi"

// DefaultServiceName is the OpenTelemetry service.name of the exported spans.
const DefaultServiceName = "cliproxyapi"

const tracesPath = "/v1/traces"

type Config struct {
	// Endpoint is the full OTLP/HTTP traces URL spans are POSTed to.
	Endpoint    string
	ProjectName string
	ServiceName string
	// Headers are the extra headers from the config file. Use ExportHeaders
	// for the headers actually sent, which include the OTEL_* environment.
	Headers map[string]string
	// KeyNames maps a client API key's caller scope to the name it is recorded under.
	KeyNames map[string]string
	// SkipScopes holds the caller scopes of the keys named in skip-keys, whose
	// requests are not exported.
	SkipScopes map[string]bool
	Timeout    time.Duration
	QueueSize  int
}

type rawConfig struct {
	Endpoint       string            `yaml:"endpoint"`
	ProjectName    string            `yaml:"project-name"`
	ServiceName    string            `yaml:"service-name"`
	Headers        map[string]string `yaml:"headers"`
	Keys           map[string]string `yaml:"keys"`
	SkipKeys       []string          `yaml:"skip-keys"`
	TimeoutSeconds *int              `yaml:"timeout-seconds"`
	QueueSize      *int              `yaml:"queue-size"`
}

// Parse reads the plugin config YAML and applies defaults. Unknown keys,
// including the host-owned `enabled` and `priority`, are ignored.
func Parse(data []byte) (Config, error) {
	var raw rawConfig
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}

	endpoint, err := tracesEndpoint(raw.Endpoint)
	if err != nil {
		return Config{}, err
	}

	cfg := Config{
		Endpoint:    endpoint,
		ProjectName: orDefault(raw.ProjectName, DefaultProjectName),
		ServiceName: orDefault(raw.ServiceName, DefaultServiceName),
		Headers:     raw.Headers,
		Timeout:     10 * time.Second,
		QueueSize:   128,
	}
	for name, key := range raw.Keys {
		name, key = strings.TrimSpace(name), strings.TrimSpace(key)
		if name == "" || key == "" {
			return Config{}, fmt.Errorf("keys: entries need a name and a key")
		}
		if cfg.KeyNames == nil {
			cfg.KeyNames = make(map[string]string, len(raw.Keys))
		}
		cfg.KeyNames[CallerScope(key)] = name
	}
	for _, name := range raw.SkipKeys {
		name = strings.TrimSpace(name)
		key, ok := raw.Keys[name]
		if !ok {
			return Config{}, fmt.Errorf("skip-keys: %q is not a name in keys", name)
		}
		if cfg.SkipScopes == nil {
			cfg.SkipScopes = make(map[string]bool, len(raw.SkipKeys))
		}
		cfg.SkipScopes[CallerScope(key)] = true
	}
	if raw.TimeoutSeconds != nil {
		if *raw.TimeoutSeconds <= 0 {
			return Config{}, fmt.Errorf("timeout-seconds must be positive, got %d", *raw.TimeoutSeconds)
		}
		cfg.Timeout = time.Duration(*raw.TimeoutSeconds) * time.Second
	}
	if raw.QueueSize != nil {
		if *raw.QueueSize <= 0 {
			return Config{}, fmt.Errorf("queue-size must be positive, got %d", *raw.QueueSize)
		}
		cfg.QueueSize = *raw.QueueSize
	}
	return cfg, nil
}

// ExportHeaders returns the headers sent with each export: the OpenTelemetry
// environment's OTEL_EXPORTER_OTLP_HEADERS, overridden by
// OTEL_EXPORTER_OTLP_TRACES_HEADERS, overridden by the config file's headers.
// Keys compare case-insensitively. This keeps secrets such as an API key in
// the environment while the config file stays shareable.
func ExportHeaders(cfg Config, getenv func(string) string) map[string]string {
	merged := map[string]string{}
	set := func(k, v string) {
		k = http.CanonicalHeaderKey(strings.TrimSpace(k))
		if k != "" {
			merged[k] = v
		}
	}
	for _, name := range []string{"OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_TRACES_HEADERS"} {
		for k, v := range parseEnvHeaders(getenv(name)) {
			set(k, v)
		}
	}
	for k, v := range cfg.Headers {
		set(k, v)
	}
	return merged
}

// parseEnvHeaders parses the OTEL_EXPORTER_OTLP_*HEADERS format: a comma
// separated list of key=value pairs whose values are percent-encoded.
// Malformed pairs are skipped, as the OpenTelemetry SDKs do.
func parseEnvHeaders(s string) map[string]string {
	out := map[string]string{}
	for _, pair := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(pair, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			continue
		}
		if dec, err := url.PathUnescape(strings.TrimSpace(v)); err == nil {
			out[k] = dec
		}
	}
	return out
}

// tracesEndpoint accepts either a base URL (http://phoenix:6006) or the full
// traces URL, and returns the full traces URL.
func tracesEndpoint(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = DefaultEndpoint
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("endpoint %q: %w", raw, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("endpoint %q must be an absolute http(s) URL", raw)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(u.Path, tracesPath) {
		u.Path += tracesPath
	}
	return u.String(), nil
}

// CallerScope reproduces CLIProxyAPI's caller scope for a client API key
// (sdk/cliproxy/session.CallerScope), so keys can be named without the
// plugin ever handling the key a request used.
func CallerScope(apiKey string) string {
	sum := sha256.Sum256([]byte("cli-proxy-api:caller-scope:v1\x00" + strings.TrimSpace(apiKey)))
	return hex.EncodeToString(sum[:])
}

func orDefault(v, def string) string {
	if v = strings.TrimSpace(v); v != "" {
		return v
	}
	return def
}
