package config

import (
	"reflect"
	"testing"
	"time"
)

func TestParseDefaults(t *testing.T) {
	cfg, err := Parse([]byte("enabled: true\npriority: 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Endpoint:    "http://localhost:6006/v1/traces",
		ProjectName: "cliproxyapi",
		ServiceName: "cliproxyapi",
		Timeout:     10 * time.Second,
		QueueSize:   128,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("defaults = %+v", cfg)
	}
}

func TestParseEndpoint(t *testing.T) {
	cases := map[string]string{
		"http://phoenix.lan:6006":                "http://phoenix.lan:6006/v1/traces",
		"https://phoenix.example.com/":           "https://phoenix.example.com/v1/traces",
		"https://gw.example.com/phoenix":         "https://gw.example.com/phoenix/v1/traces",
		"http://phoenix.lan:6006/v1/traces":      "http://phoenix.lan:6006/v1/traces",
		"  http://phoenix.lan:6006/v1/traces/  ": "http://phoenix.lan:6006/v1/traces",
	}
	for in, want := range cases {
		cfg, err := Parse([]byte("endpoint: \"" + in + "\""))
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if cfg.Endpoint != want {
			t.Errorf("%q -> %q, want %q", in, cfg.Endpoint, want)
		}
	}
}

func TestParseOverrides(t *testing.T) {
	cfg, err := Parse([]byte(`
keys:
  laptop: " sk-laptop "
project-name: agents
service-name: proxy
timeout-seconds: 3
queue-size: 8
headers:
  X-Tenant: home
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.KeyNames[CallerScope("sk-laptop")] != "laptop" || cfg.ProjectName != "agents" || cfg.ServiceName != "proxy" ||
		cfg.Timeout != 3*time.Second || cfg.QueueSize != 8 || cfg.Headers["X-Tenant"] != "home" {
		t.Errorf("cfg = %+v", cfg)
	}
}

func TestParseRejectsInvalid(t *testing.T) {
	for _, in := range []string{
		"endpoint: phoenix.lan:6006",
		"endpoint: ftp://phoenix.lan",
		"timeout-seconds: 0",
		"queue-size: -1",
		"headers: [1, 2]",
		"keys:\n  laptop: \"\"",
		"keys:\n  laptop: sk-a\nskip-keys: [desktop]",
	} {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("%q: expected error", in)
		}
	}
}

func TestExportHeadersMergesEnvironment(t *testing.T) {
	env := map[string]string{
		"OTEL_EXPORTER_OTLP_HEADERS":        "authorization=Bearer%20general,x-a=1, bad-pair ,x-b=2",
		"OTEL_EXPORTER_OTLP_TRACES_HEADERS": "Authorization=Bearer%20phoenix-key,x-c=3",
	}
	cfg := Config{Headers: map[string]string{"x-b": "from-config", "X-D": "4"}}
	got := ExportHeaders(cfg, func(k string) string { return env[k] })
	want := map[string]string{
		// The traces-specific variable wins over the general one.
		"Authorization": "Bearer phoenix-key",
		"X-A":           "1",
		// The config file wins over the environment, whatever the key's case.
		"X-B": "from-config",
		"X-C": "3",
		"X-D": "4",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("headers = %v\nwant      %v", got, want)
	}

	if got := ExportHeaders(Config{}, func(string) string { return "" }); len(got) != 0 {
		t.Errorf("no headers configured, got %v", got)
	}
}

// The expected value is CLIProxyAPI's caller_scope for the client key
// "e2e-key", captured from a live v8.0.21 host.
func TestCallerScopeMatchesHost(t *testing.T) {
	if got := CallerScope("e2e-key"); got != "bb6e8f1f33c302db02640c8728ce3c6b77229e2e5e92975329de0b9cd4f38915" {
		t.Errorf("CallerScope = %s", got)
	}
}

func TestParseSkipKeys(t *testing.T) {
	cfg, err := Parse([]byte("keys:\n  laptop: sk-a\n  memory: sk-b\nskip-keys: [memory]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SkipScopes[CallerScope("sk-b")] || cfg.SkipScopes[CallerScope("sk-a")] {
		t.Errorf("SkipScopes = %v, want only memory's scope", cfg.SkipScopes)
	}
}
