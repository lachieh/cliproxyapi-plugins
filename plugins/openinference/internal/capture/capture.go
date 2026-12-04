// Package capture assembles complete request/response exchanges from the
// separate hook calls CLIProxyAPI makes for one request.
//
// The host calls request.intercept_before and request.intercept_after as a
// request is routed, response.intercept_after for successful non-streaming
// responses, response.intercept_stream_chunk for each streamed chunk, and
// request.complete once the request ends. All of them share a RequestID.
package capture

import (
	"net/http"
	"sync"
	"time"
)

// The host serializes its pluginapi structs with plain encoding/json, so the
// wire keys are the Go field names. Only the fields this plugin reads are
// declared.

// Metadata is the host's per-request metadata map.
type Metadata struct {
	// CallerScope identifies the client API key that authenticated the request.
	CallerScope string `json:"caller_scope"`
}

// RequestIntercept is the request.intercept_before/after payload. The plugin
// asks the host to omit its body.
type RequestIntercept struct {
	RequestID string
	// ToFormat is the upstream protocol, set once a credential is selected.
	ToFormat string
	// Model is the upstream model once a credential is selected.
	Model string
}

// ResponseIntercept is the response.intercept_after payload.
type ResponseIntercept struct {
	// Kind is "execution", "model_list" or "count_tokens"; empty on older hosts.
	Kind            string
	RequestID       string
	SourceFormat    string
	Model           string
	RequestedModel  string
	RequestHeaders  http.Header
	OriginalRequest []byte
	Body            []byte
	StatusCode      int
	Metadata        Metadata
}

// StreamChunk is the response.intercept_stream_chunk payload.
type StreamChunk struct {
	RequestID       string
	SourceFormat    string
	Model           string
	RequestedModel  string
	RequestHeaders  http.Header
	OriginalRequest []byte
	Body            []byte
	ChunkIndex      int
	Metadata        Metadata
}

// streamHeaderInitIndex marks the header-only call that precedes a stream's
// payload chunks and is the only call guaranteed to carry OriginalRequest.
const streamHeaderInitIndex = -1

// Completion is the request.complete payload.
type Completion struct {
	RequestID string
	// TraceID identifies the inbound HTTP request, which can run several executions.
	TraceID        string
	SourceFormat   string
	Model          string
	RequestedModel string
	Stream         bool
	Outcome        string
	StatusCode     int
	Error          string
	StartedAt      time.Time
	CompletedAt    time.Time
	Metadata       Metadata
}

// Outcomes reported by request.complete.
const (
	OutcomeSucceeded = "succeeded"
	OutcomeFailed    = "failed"
	OutcomeRejected  = "rejected"
	OutcomeCanceled  = "canceled"
)

// Exchange is one finished request, in the client-facing protocol identified
// by SourceFormat. A failed request may have no Request or Response.
type Exchange struct {
	RequestID      string
	TraceID        string
	SourceFormat   string
	Model          string
	RequestedModel string
	// UpstreamFormat and UpstreamModel are what the request was routed to.
	UpstreamFormat string
	UpstreamModel  string
	Stream         bool
	CallerScope    string
	RequestHeaders http.Header
	Request        []byte
	// Response is the JSON body, or for streams the SSE stream as sent to the client.
	Response    []byte
	StatusCode  int
	Outcome     string
	Error       string
	StartedAt   time.Time
	CompletedAt time.Time
}

// Failed reports whether the request ended in an error.
func (x Exchange) Failed() bool {
	return x.Outcome == OutcomeFailed || x.Outcome == OutcomeRejected || x.StatusCode >= 400
}

// MaxResponseBytes bounds the memory one streamed response may hold.
const MaxResponseBytes = 16 << 20

type pending struct {
	exchange  Exchange
	firstSeen time.Time
	// complete is set once a non-streaming response body has arrived.
	complete bool
	overflow bool
}

// Recorder tracks in-flight requests. It is safe for concurrent use.
type Recorder struct {
	mu       sync.Mutex
	inFlight map[string]*pending
}

func NewRecorder() *Recorder {
	return &Recorder{inFlight: make(map[string]*pending)}
}

// entry returns the request's pending state, creating it. Callers hold r.mu.
func (r *Recorder) entry(id string, now time.Time) *pending {
	p, ok := r.inFlight[id]
	if !ok {
		p = &pending{exchange: Exchange{RequestID: id}, firstSeen: now}
		r.inFlight[id] = p
	}
	return p
}

// ObserveRoute records where a request was routed. Only the after-auth call
// carries the upstream protocol; on retries the last attempt wins.
func (r *Recorder) ObserveRoute(ev RequestIntercept, now time.Time) {
	if ev.RequestID == "" || ev.ToFormat == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.entry(ev.RequestID, now)
	p.exchange.UpstreamFormat = ev.ToFormat
	p.exchange.UpstreamModel = ev.Model
}

func (r *Recorder) ObserveResponse(ev ResponseIntercept, now time.Time) {
	if ev.RequestID == "" || (ev.Kind != "" && ev.Kind != "execution") {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.entry(ev.RequestID, now)
	x := &p.exchange
	x.SourceFormat, x.Model, x.RequestedModel = ev.SourceFormat, ev.Model, ev.RequestedModel
	x.CallerScope = ev.Metadata.CallerScope
	x.RequestHeaders = ev.RequestHeaders
	x.Request, x.Response, x.StatusCode = ev.OriginalRequest, ev.Body, ev.StatusCode
	x.Stream = false
	p.complete = true
	p.overflow = len(ev.Body) > MaxResponseBytes
}

func (r *Recorder) ObserveStreamChunk(ev StreamChunk, now time.Time) {
	if ev.RequestID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if ev.ChunkIndex == streamHeaderInitIndex {
		// A bootstrap retry repeats header-init under the same RequestID, so
		// this also discards anything captured from the failed attempt.
		p := r.entry(ev.RequestID, now)
		x := &p.exchange
		x.SourceFormat, x.Model, x.RequestedModel = ev.SourceFormat, ev.Model, ev.RequestedModel
		x.CallerScope = ev.Metadata.CallerScope
		x.RequestHeaders = ev.RequestHeaders
		x.Request, x.Response = ev.OriginalRequest, nil
		x.Stream = true
		p.overflow = false
		return
	}
	p, ok := r.inFlight[ev.RequestID]
	if !ok || p.overflow || !p.exchange.Stream {
		return
	}
	p.exchange.Response = appendSSE(p.exchange.Response, ev.Body)
	if len(p.exchange.Response) > MaxResponseBytes {
		p.overflow = true
		p.exchange.Response = nil
	}
}

// Complete removes the request and returns its exchange if it is worth
// recording: any failed or rejected request, a success with a response, and
// a canceled stream that produced output. Oversized responses are skipped.
func (r *Recorder) Complete(ev Completion) (Exchange, bool) {
	r.mu.Lock()
	p, ok := r.inFlight[ev.RequestID]
	delete(r.inFlight, ev.RequestID)
	r.mu.Unlock()

	var x Exchange
	if ok {
		if p.overflow {
			return Exchange{}, false
		}
		x = p.exchange
	} else {
		x = Exchange{RequestID: ev.RequestID}
	}
	x.TraceID = ev.TraceID
	x.Outcome = ev.Outcome
	x.Error = ev.Error
	x.StartedAt, x.CompletedAt = ev.StartedAt, ev.CompletedAt
	if ev.StatusCode != 0 {
		x.StatusCode = ev.StatusCode
	}
	if x.SourceFormat == "" {
		x.SourceFormat = ev.SourceFormat
	}
	if x.Model == "" {
		x.Model = ev.Model
	}
	if x.RequestedModel == "" {
		x.RequestedModel = ev.RequestedModel
	}
	if x.CallerScope == "" {
		x.CallerScope = ev.Metadata.CallerScope
	}
	if len(x.Request) == 0 {
		// No response hook ran, so only the completion knows.
		x.Stream = ev.Stream
	}

	switch ev.Outcome {
	case OutcomeFailed, OutcomeRejected:
	case OutcomeSucceeded, OutcomeCanceled:
		if len(x.Request) == 0 || len(x.Response) == 0 {
			return Exchange{}, false
		}
	default:
		return Exchange{}, false
	}
	if x.Stream && len(x.Response) > 0 {
		x.Response = terminateFrame(x.Response)
	}
	return x, true
}

// Sweep drops requests first seen before cutoff, which covers hosts that
// never deliver request.complete. Finished non-streaming exchanges are
// returned so they are still recorded; partial streams are discarded.
func (r *Recorder) Sweep(cutoff time.Time) []Exchange {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Exchange
	for id, p := range r.inFlight {
		if p.firstSeen.After(cutoff) {
			continue
		}
		delete(r.inFlight, id)
		if p.complete && !p.overflow && len(p.exchange.Request) > 0 && len(p.exchange.Response) > 0 {
			x := p.exchange
			x.Outcome = OutcomeSucceeded
			x.StartedAt, x.CompletedAt = p.firstSeen, p.firstSeen
			out = append(out, x)
		}
	}
	return out
}

// Len reports how many requests are being tracked.
func (r *Recorder) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.inFlight)
}
