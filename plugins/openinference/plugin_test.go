package main

import (
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/lachieh/cliproxyapi-plugins/internal/cabi"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/config"
)

// receiver is an OTLP/HTTP traces endpoint that decodes what it receives.
type receiver struct {
	mu        sync.Mutex
	resources []*tracepb.ResourceSpans
	headers   []http.Header
}

func (rc *receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/traces" || r.Header.Get("Content-Type") != "application/x-protobuf" {
		http.Error(w, "unsupported", http.StatusUnsupportedMediaType)
		return
	}
	var body io.Reader = r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		body = gz
	}
	raw, _ := io.ReadAll(body)
	var req collectortrace.ExportTraceServiceRequest
	if err := proto.Unmarshal(raw, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	rc.mu.Lock()
	rc.resources = append(rc.resources, req.ResourceSpans...)
	rc.headers = append(rc.headers, r.Header.Clone())
	rc.mu.Unlock()
	out, _ := proto.Marshal(&collectortrace.ExportTraceServiceResponse{})
	w.Header().Set("Content-Type", "application/x-protobuf")
	_, _ = w.Write(out)
}

func attrMap(kvs []*commonpb.KeyValue) map[string]*commonpb.AnyValue {
	m := map[string]*commonpb.AnyValue{}
	for _, kv := range kvs {
		m[kv.Key] = kv.Value
	}
	return m
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// call sends a host-shaped request. The host encodes pluginapi structs with
// encoding/json, so keys are Go field names and []byte fields are base64.
func call(t *testing.T, p *plugin, method string, payload map[string]any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(payload)
	result, err := p.handle(method, raw)
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	out, _ := json.Marshal(result)
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	return m
}

func noEnv(string) string { return "" }

func TestPluginExportsSpans(t *testing.T) {
	rc := &receiver{}
	srv := httptest.NewServer(rc)
	defer srv.Close()

	env := map[string]string{"OTEL_EXPORTER_OTLP_TRACES_HEADERS": "authorization=Bearer%20phoenix-key"}
	p := newPlugin(func(string, string, map[string]any) {}, func(k string) string { return env[k] })
	reg := call(t, p, "plugin.register", map[string]any{
		"config_yaml":    b64("enabled: true\nendpoint: " + srv.URL + "\nproject-name: agents\nheaders:\n  X-Tenant: home\nkeys:\n  laptop: sk-laptop\n"),
		"schema_version": 11,
	})
	if reg["schema_version"] != 7.0 {
		t.Errorf("schema_version = %v", reg["schema_version"])
	}
	caps := reg["capabilities"].(map[string]any)
	for _, c := range []string{"request_interceptor", "request_interceptor_omit_body_before", "request_interceptor_omit_body_after", "response_interceptor", "response_stream_interceptor", "request_lifecycle_plugin"} {
		if caps[c] != true {
			t.Errorf("capability %s not declared", c)
		}
	}
	scope := config.CallerScope("sk-laptop")

	// A streamed Claude Code request routed to the Claude upstream.
	if res := call(t, p, "request.intercept_after", map[string]any{"RequestID": "req-stream", "ToFormat": "claude", "Model": "claude-sonnet-4-5-20250929"}); len(res) != 0 {
		t.Errorf("request interceptor must not change the request, returned %v", res)
	}
	call(t, p, "response.intercept_stream_chunk", map[string]any{
		"RequestID": "req-stream", "SourceFormat": "claude", "Model": "claude-sonnet-4-5", "RequestedModel": "claude-sonnet-4-5", "ChunkIndex": -1,
		"Metadata":        map[string]any{"caller_scope": scope},
		"RequestHeaders":  map[string]any{"User-Agent": []string{"claude-cli/2.1.0 (external, cli)"}, "X-Claude-Code-Session-Id": []string{"cc-session"}},
		"OriginalRequest": b64(`{"model":"claude-sonnet-4-5","stream":true,"system":"Primary working directory: /Users/me/proj\n","messages":[{"role":"user","content":"hi"}]}`),
	})
	for i, chunk := range []string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-5-20250929\",\"content\":[],\"usage\":{\"input_tokens\":3,\"cache_read_input_tokens\":7,\"output_tokens\":1}}}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n",
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n",
	} {
		if res := call(t, p, "response.intercept_stream_chunk", map[string]any{"RequestID": "req-stream", "ChunkIndex": i, "Body": b64(chunk)}); len(res) != 0 {
			t.Errorf("chunk interceptor must pass through unchanged, returned %v", res)
		}
	}
	call(t, p, "request.complete", map[string]any{
		"RequestID": "req-stream", "TraceID": "http-1", "Outcome": "succeeded", "StatusCode": 200,
		"StartedAt": "2026-12-04T10:00:00Z", "CompletedAt": "2026-12-04T10:00:02Z",
	})

	// A non-streaming Gemini request.
	call(t, p, "response.intercept_after", map[string]any{
		"Kind": "execution", "RequestID": "req-gemini", "SourceFormat": "gemini", "Model": "gemini-2.5-pro", "StatusCode": 200,
		"OriginalRequest": b64(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		"Body":            b64(`{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":"STOP"}],"modelVersion":"gemini-2.5-pro"}`),
	})
	call(t, p, "request.complete", map[string]any{"RequestID": "req-gemini", "Outcome": "succeeded", "StatusCode": 200})

	// A model list is not a model call.
	call(t, p, "response.intercept_after", map[string]any{"Kind": "model_list", "RequestID": "req-models", "SourceFormat": "openai", "OriginalRequest": b64(`{}`), "Body": b64(`{"data":[]}`)})
	call(t, p, "request.complete", map[string]any{"RequestID": "req-models", "Outcome": "succeeded"})

	// A request that failed upstream before any response.
	call(t, p, "request.complete", map[string]any{
		"RequestID": "req-failed", "SourceFormat": "openai-response", "RequestedModel": "gpt-5-codex", "Stream": true,
		"Outcome": "failed", "StatusCode": 429, "Error": "rate limited", "Metadata": map[string]any{"caller_scope": scope},
	})

	p.shutdown()

	rc.mu.Lock()
	defer rc.mu.Unlock()
	spans := map[string]*tracepb.Span{}
	for _, rs := range rc.resources {
		res := attrMap(rs.Resource.Attributes)
		if res["openinference.project.name"].GetStringValue() != "agents" || res["service.name"].GetStringValue() != "cliproxyapi" {
			t.Errorf("resource = %v", rs.Resource.Attributes)
		}
		for _, ss := range rs.ScopeSpans {
			for _, sp := range ss.Spans {
				var meta map[string]any
				_ = json.Unmarshal([]byte(attrMap(sp.Attributes)["metadata"].GetStringValue()), &meta)
				spans[meta["request_id"].(string)] = sp
			}
		}
	}
	if len(spans) != 3 {
		t.Fatalf("received %d spans, want 3: %v", len(spans), spans)
	}
	for _, h := range rc.headers {
		if h.Get("Authorization") != "Bearer phoenix-key" || h.Get("X-Tenant") != "home" {
			t.Errorf("export headers = %v", h)
		}
	}

	stream := spans["req-stream"]
	a := attrMap(stream.Attributes)
	wantStr := map[string]string{
		"openinference.span.kind":               "LLM",
		"llm.system":                            "anthropic",
		"llm.provider":                          "anthropic",
		"llm.model_name":                        "claude-sonnet-4-5-20250929",
		"llm.request.model_name":                "claude-sonnet-4-5",
		"session.id":                            "cc-session",
		"user.id":                               "laptop",
		"llm.input_messages.0.message.role":     "system",
		"llm.input_messages.1.message.content":  "hi",
		"llm.output_messages.0.message.role":    "assistant",
		"llm.output_messages.0.message.content": "hello",
		"llm.finish_reason":                     "end_turn",
		"input.mime_type":                       "application/json",
		"output.mime_type":                      "application/json",
	}
	for k, v := range wantStr {
		if got := a[k].GetStringValue(); got != v {
			t.Errorf("stream %s = %q, want %q", k, got, v)
		}
	}
	if a["llm.token_count.prompt"].GetIntValue() != 10 || a["llm.token_count.completion"].GetIntValue() != 2 || a["llm.token_count.prompt_details.cache_read"].GetIntValue() != 7 {
		t.Errorf("token counts = %v %v", a["llm.token_count.prompt"], a["llm.token_count.completion"])
	}
	if stream.Name != "anthropic.messages" || stream.EndTimeUnixNano-stream.StartTimeUnixNano != 2e9 || stream.Status.GetCode() != tracepb.Status_STATUS_CODE_OK {
		t.Errorf("stream span %s %d..%d %v", stream.Name, stream.StartTimeUnixNano, stream.EndTimeUnixNano, stream.Status)
	}
	if tags := a["tag.tags"].GetArrayValue().GetValues(); len(tags) != 1 || tags[0].GetStringValue() != "claude" {
		t.Errorf("tags = %v", tags)
	}
	var meta map[string]any
	_ = json.Unmarshal([]byte(a["metadata"].GetStringValue()), &meta)
	if meta["cwd"] != "/Users/me/proj" || meta["http_request_id"] != "http-1" || meta["stream"] != true {
		t.Errorf("metadata = %v", meta)
	}

	gem := attrMap(spans["req-gemini"].Attributes)
	if gem["llm.system"].GetStringValue() != "google" || gem["llm.output_messages.0.message.role"].GetStringValue() != "model" {
		t.Errorf("gemini span = %v", spans["req-gemini"].Attributes)
	}

	failed := spans["req-failed"]
	fa := attrMap(failed.Attributes)
	if failed.Status.GetCode() != tracepb.Status_STATUS_CODE_ERROR || failed.Status.GetMessage() != "rate limited" ||
		fa["llm.model_name"].GetStringValue() != "gpt-5-codex" || fa["user.id"].GetStringValue() != "laptop" || fa["input.value"] != nil {
		t.Errorf("failed span = %v %v", failed.Status, failed.Attributes)
	}
	if stream.TraceId == nil || string(stream.TraceId) == string(failed.TraceId) {
		t.Error("each request must be its own trace")
	}
}

func TestPluginKeepsRegisteringWithInvalidConfig(t *testing.T) {
	var errCount int
	p := newPlugin(func(level, _ string, _ map[string]any) {
		if level == "error" {
			errCount++
		}
	}, noEnv)
	reg := call(t, p, "plugin.register", map[string]any{"config_yaml": b64("endpoint: not a url\n"), "schema_version": 2})
	if reg["schema_version"] != 2.0 || reg["metadata"] == nil {
		t.Errorf("registration = %v", reg)
	}
	if errCount != 1 || p.pipeline.Load() != nil {
		t.Errorf("errors=%d pipeline=%v", errCount, p.pipeline.Load())
	}
	p.shutdown()
}

func TestUnknownMethod(t *testing.T) {
	p := newPlugin(func(string, string, map[string]any) {}, noEnv)
	_, err := p.handle("model.static", nil)
	var e *cabi.Error
	if !errors.As(err, &e) || e.Code != "unknown_method" {
		t.Errorf("err = %v", err)
	}
}

func TestPluginReconfigure(t *testing.T) {
	p := newPlugin(func(string, string, map[string]any) {}, noEnv)
	defer p.shutdown()
	register := func(yaml string) {
		call(t, p, "plugin.reconfigure", map[string]any{"config_yaml": b64(yaml), "schema_version": 7})
	}

	register("endpoint: http://a:6006\n")
	first := p.pipeline.Load()
	register("enabled: true\nendpoint: http://a:6006\n")
	if p.pipeline.Load() != first {
		t.Error("unchanged config replaced the pipeline")
	}
	register("endpoint: http://b:6006\n")
	if p.pipeline.Load() == first {
		t.Error("changed config kept the old pipeline")
	}
	register("endpoint: ::bad\n")
	if p.config.Endpoint != "http://b:6006/v1/traces" {
		t.Errorf("invalid config replaced settings: %s", p.config.Endpoint)
	}
}

func TestPluginResumesAfterAbortedUnload(t *testing.T) {
	p := newPlugin(func(string, string, map[string]any) {}, noEnv)
	cfg := map[string]any{"config_yaml": b64("endpoint: http://a:6006\n"), "schema_version": 7}
	call(t, p, "plugin.register", cfg)
	call(t, p, "plugin.quiesce", nil)
	if p.pipeline.Load() != nil {
		t.Fatal("quiesce left the pipeline running")
	}
	call(t, p, "plugin.reconfigure", cfg)
	if p.pipeline.Load() == nil {
		t.Error("reconfigure after quiesce did not resume recording")
	}
	p.shutdown()
}
