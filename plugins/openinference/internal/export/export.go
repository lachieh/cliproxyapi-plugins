// Package export turns captured exchanges into OpenInference spans and
// exports them over OTLP/HTTP, off the proxy's request path.
package export

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/capture"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/config"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/delta"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/identity"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/llm"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/span"
)

// Logger receives diagnostics. level is one of debug, info, warn, error.
type Logger func(level, message string, fields map[string]any)

// Batching. A session's first span carries its whole input twice (as
// input.value and as flattened messages), so a span can be several MiB.
// Phoenix reads and parses each OTLP request whole, so batches stay small by
// count; gzip shrinks the repeated text several times over.
const (
	maxExportBatchSize = 8
	maxSpanQueue       = 32
	batchTimeout       = 2 * time.Second
)

// Pipeline holds exchanges in a bounded queue, converts them to spans on a
// worker goroutine and exports them in batches. Enqueue never blocks.
type Pipeline struct {
	log      Logger
	keyNames map[string]string
	skip     map[string]bool
	tp       *sdktrace.TracerProvider
	tracer   trace.Tracer
	exporter *loggingExporter
	sessions *delta.Tracker

	mu     sync.RWMutex
	closed bool
	queue  chan capture.Exchange
	done   chan struct{}

	dropped atomic.Int64
}

// New starts a pipeline exporting to cfg.Endpoint. getenv supplies the
// OTEL_EXPORTER_OTLP_*HEADERS variables.
func New(cfg config.Config, log Logger, getenv func(string) string) (*Pipeline, error) {
	opts := []otlptracehttp.Option{
		otlptracehttp.WithEndpointURL(cfg.Endpoint),
		otlptracehttp.WithTimeout(cfg.Timeout),
		otlptracehttp.WithCompression(otlptracehttp.GzipCompression),
	}
	// WithHeaders replaces the exporter's own reading of the environment, so
	// the environment and config headers are merged first.
	if h := config.ExportHeaders(cfg, getenv); len(h) > 0 {
		opts = append(opts, otlptracehttp.WithHeaders(h))
	}
	inner, err := otlptracehttp.New(context.Background(), opts...)
	if err != nil {
		return nil, err
	}
	exp := &loggingExporter{SpanExporter: inner, log: log, endpoint: cfg.Endpoint}

	res := resource.NewSchemaless(
		attribute.String("service.name", cfg.ServiceName),
		attribute.String("openinference.project.name", cfg.ProjectName),
	)
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		// Flattened conversations need far more than the default 128
		// attributes, and values must not be cut.
		sdktrace.WithRawSpanLimits(sdktrace.SpanLimits{
			AttributeValueLengthLimit:   -1,
			AttributeCountLimit:         -1,
			EventCountLimit:             sdktrace.DefaultEventCountLimit,
			LinkCountLimit:              sdktrace.DefaultLinkCountLimit,
			AttributePerEventCountLimit: sdktrace.DefaultAttributePerEventCountLimit,
			AttributePerLinkCountLimit:  sdktrace.DefaultAttributePerLinkCountLimit,
		}),
		// Blocking moves backpressure onto the exchange queue below, which
		// drops with a warning instead of silently.
		sdktrace.WithBatcher(exp,
			sdktrace.WithMaxExportBatchSize(maxExportBatchSize),
			sdktrace.WithMaxQueueSize(maxSpanQueue),
			sdktrace.WithBatchTimeout(batchTimeout),
			sdktrace.WithBlocking(),
		),
	)
	p := &Pipeline{
		log:      log,
		keyNames: cfg.KeyNames,
		skip:     cfg.SkipScopes,
		tp:       tp,
		tracer:   tp.Tracer("github.com/lachieh/cliproxyapi-plugins/plugins/openinference"),
		exporter: exp,
		sessions: delta.NewTracker(delta.DefaultMaxSessions, delta.DefaultMaxBranches, delta.DefaultIdleTTL),
		queue:    make(chan capture.Exchange, cfg.QueueSize),
		done:     make(chan struct{}),
	}
	go p.work()
	return p, nil
}

// Enqueue schedules an exchange for export without blocking. When the queue
// is full the exchange is dropped.
func (p *Pipeline) Enqueue(x capture.Exchange) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed || p.skip[x.CallerScope] {
		return
	}
	select {
	case p.queue <- x:
	default:
		if n := p.dropped.Add(1); n == 1 || n%100 == 0 {
			p.log("warn", "openinference: queue full, dropping requests", map[string]any{"dropped_total": n})
		}
	}
}

func (p *Pipeline) work() {
	defer close(p.done)
	for x := range p.queue {
		p.record(x)
	}
}

func (p *Pipeline) record(x capture.Exchange) {
	c := llm.Parse(x.SourceFormat, x.Request, x.Response, x.Stream)
	id := identity.Identify(x.RequestHeaders, x.Request, x.CallerScope, p.keyNames)
	d, commit := p.sessions.Diff(sessionKey(x, id), c)
	s := span.Build(x, c, id, d)

	start, end := x.StartedAt, x.CompletedAt
	if start.IsZero() {
		start = end
	}
	if start.IsZero() {
		start = time.Now()
	}
	if end.Before(start) {
		end = start
	}
	_, sp := p.tracer.Start(context.Background(), s.Name,
		trace.WithTimestamp(start),
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(s.Attributes...),
	)
	sp.SetStatus(s.Status, s.StatusMessage)
	sp.End(trace.WithTimestamp(end))
	commit(sp.SpanContext().SpanID().String())
}

// sessionKey names the conversation a call belongs to. A Claude Code
// subagent shares its parent's session but has its own conversation, and the
// same session ID under another key or protocol is not the same history.
func sessionKey(x capture.Exchange, id identity.Identity) string {
	if id.SessionID == "" {
		return ""
	}
	return strings.Join([]string{x.SourceFormat, id.User, id.SessionID, id.AgentID}, "\x00")
}

// Close stops accepting exchanges, converts the queued ones and flushes
// their spans until ctx ends.
func (p *Pipeline) Close(ctx context.Context) {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.queue)
	}
	p.mu.Unlock()
	select {
	case <-p.done:
	case <-ctx.Done():
	}
	_ = p.tp.Shutdown(ctx)
}

// Stats reports spans exported and failed, and exchanges dropped.
func (p *Pipeline) Stats() (exported, failed, dropped int64) {
	return p.exporter.sent.Load(), p.exporter.failed.Load(), p.dropped.Load()
}

// loggingExporter counts exports and logs a failing collector once, and
// again when it recovers, instead of once per batch.
type loggingExporter struct {
	sdktrace.SpanExporter
	log      Logger
	endpoint string

	failing atomic.Bool
	sent    atomic.Int64
	failed  atomic.Int64
}

func (e *loggingExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	err := e.SpanExporter.ExportSpans(ctx, spans)
	if err != nil {
		e.failed.Add(int64(len(spans)))
		if !e.failing.Swap(true) {
			e.log("warn", "openinference: export failing", map[string]any{"endpoint": e.endpoint, "error": err.Error()})
		} else {
			e.log("debug", "openinference: export failed", map[string]any{"error": err.Error()})
		}
		return err
	}
	e.sent.Add(int64(len(spans)))
	if e.failing.Swap(false) {
		e.log("info", "openinference: export recovered", map[string]any{"endpoint": e.endpoint})
	}
	return nil
}
