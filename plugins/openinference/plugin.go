package main

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lachieh/cliproxyapi-plugins/internal/cabi"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/capture"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/config"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/export"
)

// version is set at release build time with -ldflags "-X main.version=...".
var version = "0.0.0-dev"

const (
	repository = "https://github.com/lachieh/cliproxyapi-plugins"
	logo       = "https://raw.githubusercontent.com/lachieh/cliproxyapi-plugins/main/plugins/openinference/assets/icon.svg"

	// maxSchemaVersion is the newest host plugin schema this plugin
	// understands. From schema 3 the host omits request bodies from stream
	// payload chunks, which the recorder handles by caching them from the
	// header-init call. Schema 7 lets the request interceptor opt out of
	// request bodies, since it only reads where a request was routed.
	maxSchemaVersion = 7

	// staleAfter bounds how long a request is tracked without request.complete.
	staleAfter    = 10 * time.Minute
	sweepInterval = time.Minute
	closeTimeout  = 5 * time.Second
)

// plugin holds everything the host's calls share. Host calls arrive
// concurrently from many request goroutines.
type plugin struct {
	log      export.Logger
	getenv   func(string) string
	recorder *capture.Recorder
	now      func() time.Time

	pipeline atomic.Pointer[export.Pipeline]

	configMu sync.Mutex
	config   *config.Config

	startSweeper sync.Once
}

func newPlugin(log export.Logger, getenv func(string) string) *plugin {
	return &plugin{log: log, getenv: getenv, recorder: capture.NewRecorder(), now: time.Now}
}

func (p *plugin) handle(method string, request []byte) (any, error) {
	decode := func(v any) error {
		if err := json.Unmarshal(request, v); err != nil {
			return fmt.Errorf("decode %s: %w", method, err)
		}
		return nil
	}
	switch method {
	case "plugin.register", "plugin.reconfigure":
		var req struct {
			ConfigYAML    []byte `json:"config_yaml"`
			SchemaVersion int    `json:"schema_version"`
		}
		if err := decode(&req); err != nil {
			return nil, err
		}
		p.configure(req.ConfigYAML)
		return registration(req.SchemaVersion), nil

	case "request.intercept_before", "request.intercept_after":
		var ev capture.RequestIntercept
		if err := decode(&ev); err != nil {
			return nil, err
		}
		p.recorder.ObserveRoute(ev, p.now())
		return struct{}{}, nil

	case "response.intercept_after":
		var ev capture.ResponseIntercept
		if err := decode(&ev); err != nil {
			return nil, err
		}
		p.recorder.ObserveResponse(ev, p.now())
		return struct{}{}, nil

	case "response.intercept_stream_chunk":
		var ev capture.StreamChunk
		if err := decode(&ev); err != nil {
			return nil, err
		}
		p.recorder.ObserveStreamChunk(ev, p.now())
		return struct{}{}, nil

	case "request.complete":
		var ev capture.Completion
		if err := decode(&ev); err != nil {
			return nil, err
		}
		if x, ok := p.recorder.Complete(ev); ok {
			p.record(x)
		}
		return struct{}{}, nil

	case "plugin.quiesce", "plugin.shutdown":
		p.shutdown()
		return struct{}{}, nil

	default:
		return nil, &cabi.Error{Code: "unknown_method", Message: "unknown method " + method}
	}
}

// configure applies a new config. An invalid config is logged and the
// previous one kept, so the plugin stays registered and its settings stay
// editable from the management UI. The host reconfigures on every config
// file change, so an unchanged config is a no-op.
func (p *plugin) configure(raw []byte) {
	cfg, err := config.Parse(raw)
	if err != nil {
		p.log("error", "openinference: invalid config, keeping previous settings", map[string]any{"error": err.Error()})
		return
	}
	p.configMu.Lock()
	defer p.configMu.Unlock()
	if p.config != nil && reflect.DeepEqual(*p.config, cfg) {
		return
	}
	pipeline, err := export.New(cfg, p.log, p.getenv)
	if err != nil {
		p.log("error", "openinference: cannot start exporter, keeping previous settings", map[string]any{"error": err.Error()})
		return
	}
	p.config = &cfg
	if old := p.pipeline.Swap(pipeline); old != nil {
		go closePipeline(old)
	}
	p.log("info", "openinference: exporting spans", map[string]any{"endpoint": cfg.Endpoint, "project": cfg.ProjectName})
	p.startSweeper.Do(func() { go p.sweep() })
}

func (p *plugin) record(x capture.Exchange) {
	if pl := p.pipeline.Load(); pl != nil {
		pl.Enqueue(x)
	}
}

// sweep runs for the life of the process; with no pipeline it only discards.
func (p *plugin) sweep() {
	for range time.Tick(sweepInterval) {
		for _, x := range p.recorder.Sweep(p.now().Add(-staleAfter)) {
			p.record(x)
		}
	}
}

func (p *plugin) shutdown() {
	p.configMu.Lock()
	defer p.configMu.Unlock()
	// Forget the config so a reconfigure after an aborted unload starts recording again.
	p.config = nil
	if pl := p.pipeline.Swap(nil); pl != nil {
		closePipeline(pl)
		exported, failed, dropped := pl.Stats()
		p.log("info", "openinference: stopped", map[string]any{"exported": exported, "failed": failed, "dropped": dropped})
	}
}

func closePipeline(pl *export.Pipeline) {
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	pl.Close(ctx)
}

type configField struct {
	Name        string
	Type        string
	Description string
}

func registration(hostSchemaVersion int) map[string]any {
	schema := min(max(hostSchemaVersion, 1), maxSchemaVersion)
	return map[string]any{
		"schema_version": schema,
		"metadata": map[string]any{
			"Name":             "OpenInference",
			"Version":          version,
			"Author":           "Lachlan Heywood",
			"GitHubRepository": repository,
			"Logo":             logo,
			"ConfigFields": []configField{
				{"endpoint", "string", "OTLP/HTTP collector URL, e.g. http://phoenix:6006. /v1/traces is appended when missing. Default: " + config.DefaultEndpoint},
				{"project-name", "string", "Project the spans are recorded in (openinference.project.name). Default: " + config.DefaultProjectName},
				{"service-name", "string", "OpenTelemetry service.name. Default: " + config.DefaultServiceName},
				{"keys", "object", "Names for client API keys (name: key), recorded as the span's user.id."},
				{"headers", "object", "Extra HTTP headers for the collector. Put secrets in OTEL_EXPORTER_OTLP_HEADERS instead; these win over it per header."},
				{"timeout-seconds", "integer", "Timeout for each export request. Default: 10"},
				{"queue-size", "integer", "Requests buffered while the collector is slow; beyond this they are dropped. Default: 128"},
			},
		},
		"capabilities": map[string]bool{
			"request_interceptor":                  true,
			"request_interceptor_omit_body_before": true,
			"request_interceptor_omit_body_after":  true,
			"response_interceptor":                 true,
			"response_stream_interceptor":          true,
			"request_lifecycle_plugin":             true,
		},
	}
}
