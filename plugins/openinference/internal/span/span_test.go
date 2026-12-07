package span

import (
	"encoding/json"
	"regexp"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/capture"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/delta"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/identity"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/llm"
)

// specNames are the OpenInference attribute names this plugin may emit, with
// list indexes written as N. Each is taken from the spec
// (spec/attributes/semantic-conventions.md and spec/content/*.md).
var specNames = map[string]bool{
	"openinference.span.kind":   true,
	"llm.system":                true,
	"llm.provider":              true,
	"llm.model_name":            true,
	"llm.request.model_name":    true,
	"llm.response.model_name":   true,
	"llm.invocation_parameters": true,
	"llm.finish_reason":         true,
	"input.value":               true,
	"input.mime_type":           true,
	"output.value":              true,
	"output.mime_type":          true,
	"session.id":                true,
	"user.id":                   true,
	"tag.tags":                  true,
	"metadata":                  true,

	"llm.tools.N.tool.name":        true,
	"llm.tools.N.tool.description": true,
	"llm.tools.N.tool.json_schema": true,

	"llm.token_count.prompt":                       true,
	"llm.token_count.completion":                   true,
	"llm.token_count.total":                        true,
	"llm.token_count.prompt_details.cache_read":    true,
	"llm.token_count.prompt_details.cache_write":   true,
	"llm.token_count.prompt_details.audio":         true,
	"llm.token_count.completion_details.reasoning": true,
	"llm.token_count.completion_details.audio":     true,
}

func init() {
	for _, list := range []string{"llm.input_messages", "llm.output_messages"} {
		m := list + ".N.message."
		for _, leaf := range []string{"role", "content", "name", "tool_call_id"} {
			specNames[m+leaf] = true
		}
		for _, tc := range []string{"id", "function.name", "function.arguments", "reasoning_signature"} {
			specNames[m+"tool_calls.N.tool_call."+tc] = true
			specNames[m+"contents.N.tool_call."+tc] = true
		}
		mc := m + "contents.N.message_content."
		for _, leaf := range []string{
			"type", "text", "id", "signature", "data", "encrypted_content",
			"image.image.url", "audio.audio.url", "video.video.url",
			"document.document.url", "document.document.content", "document.document.mime_type",
			"document.document.id", "document.document.name",
		} {
			specNames[mc+leaf] = true
		}
	}
}

var index = regexp.MustCompile(`\.\d+\.`)

func normalize(key string) string {
	// Apply twice: adjacent indexes share their dots.
	return index.ReplaceAllString(index.ReplaceAllString(key, ".N."), ".N.")
}

// everything is an exchange that exercises every attribute Build can emit.
func everything() (capture.Exchange, llm.Call, identity.Identity) {
	x := capture.Exchange{
		RequestID: "req-1", TraceID: "http-1", SourceFormat: "claude", Model: "claude-x",
		RequestedModel: "claude-x", UpstreamFormat: "claude", UpstreamModel: "claude-x-20260101",
		Stream: true, Request: []byte(`{"model":"claude-x"}`), Response: []byte("data: {}\n\n"),
		StatusCode: 200, Outcome: capture.OutcomeSucceeded,
		StartedAt: time.Unix(100, 0), CompletedAt: time.Unix(101, 0),
	}
	tc := llm.ToolCall{ID: "t1", Name: "Read", Arguments: `{"a":1}`, ReasoningSignature: "sig"}
	// Input and output messages share their attributes, so both get every kind.
	messages := []llm.Message{
		{Role: "user", Contents: []llm.Part{
			{Type: "text", Text: "look"},
			{Type: "image", URL: "https://x/y.png"},
			{Type: "audio", URL: "https://x/y.mp3"},
			{Type: "video", URL: "gs://b/c.mp4"},
			{Type: "document", URL: "https://x/d.pdf", Text: "inline", MimeType: "application/pdf", ID: "file-1", Name: "d.pdf"},
		}},
		{Role: "tool", Name: "Read", ToolCallID: "t0", Content: "ok"},
		{
			Role: "assistant",
			Contents: []llm.Part{
				{Type: "reasoning", Text: "think", ID: "rs", Signature: "s", Data: "d", EncryptedContent: "e"},
				{Type: "tool_use", ToolCall: &tc},
			},
			ToolCalls: []llm.ToolCall{tc},
		},
	}
	c := llm.Call{
		System: "anthropic", Operation: "anthropic.messages", RequestModel: "claude-x",
		InvocationParameters: `{"max_tokens":10}`,
		Input:                messages,
		Tools:                []llm.Tool{{Name: "Read", Description: "Reads", Schema: `{"name":"Read"}`}},
		Output:               messages,
		ResponseModel:        "claude-x-20260101", FinishReason: "tool_use",
		Usage: map[string]int64{
			"prompt": 10, "completion": 5, "total": 15, "prompt_details.cache_read": 1, "prompt_details.cache_write": 2,
			"prompt_details.audio": 3, "completion_details.reasoning": 4, "completion_details.audio": 0,
		},
		OutputJSON: []byte(`{"id":"msg"}`),
	}
	id := identity.Identity{User: "laptop", Harness: "claude", HarnessVersion: "2.1.0", SessionID: "s-1", Cwd: "/p", AgentID: "a-1"}
	return x, c, id
}

func TestAttributeNamesFollowSpec(t *testing.T) {
	s := full(everything())
	seen := map[string]bool{}
	for _, kv := range s.Attributes {
		name := normalize(string(kv.Key))
		if !specNames[name] {
			t.Errorf("%s (%s) is not an OpenInference attribute", kv.Key, name)
		}
		if seen[string(kv.Key)] {
			t.Errorf("%s emitted twice", kv.Key)
		}
		seen[string(kv.Key)] = true
	}
	// Every spec name the plugin knows must be reachable, or the list is stale.
	emitted := map[string]bool{}
	for k := range seen {
		emitted[normalize(k)] = true
	}
	for name := range specNames {
		if !emitted[name] {
			t.Errorf("%s is never emitted", name)
		}
	}
}

func TestBuild(t *testing.T) {
	x, c, id := everything()
	s := full(x, c, id)
	if s.Name != "anthropic.messages" || s.Status != codes.Ok {
		t.Errorf("name=%s status=%v", s.Name, s.Status)
	}
	got := map[string]attribute.Value{}
	for _, kv := range s.Attributes {
		got[string(kv.Key)] = kv.Value
	}
	want := map[string]string{
		"openinference.span.kind": "LLM",
		"llm.system":              "anthropic",
		"llm.provider":            "anthropic",
		"llm.model_name":          "claude-x-20260101",
		"llm.request.model_name":  "claude-x",
		"llm.response.model_name": "claude-x-20260101",
		"input.value":             `{"model":"claude-x"}`,
		"output.value":            `{"id":"msg"}`,
		"session.id":              "s-1",
		"user.id":                 "laptop",
		"llm.input_messages.0.message.contents.1.message_content.image.image.url": "https://x/y.png",
		"llm.output_messages.2.message.tool_calls.0.tool_call.function.arguments": `{"a":1}`,
		"llm.output_messages.2.message.contents.1.tool_call.function.name":        "Read",
	}
	for k, v := range want {
		if got[k].AsString() != v {
			t.Errorf("%s = %q, want %q", k, got[k].AsString(), v)
		}
	}
	if got["llm.token_count.total"].AsInt64() != 15 {
		t.Errorf("total tokens = %v", got["llm.token_count.total"])
	}
	if tags := got["tag.tags"].AsStringSlice(); len(tags) != 1 || tags[0] != "claude" {
		t.Errorf("tags = %v", tags)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(got["metadata"].AsString()), &meta); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]any{
		"harness": "claude", "harness_version": "2.1.0", "cwd": "/p", "agent_id": "a-1", "request_id": "req-1",
		"http_request_id": "http-1", "source_format": "claude", "upstream_format": "claude", "stream": true,
		"status_code": 200.0, "outcome": "succeeded",
	} {
		if meta[k] != v {
			t.Errorf("metadata[%s] = %v, want %v", k, meta[k], v)
		}
	}
}

func TestBuildStatus(t *testing.T) {
	cases := []struct {
		x       capture.Exchange
		code    codes.Code
		message string
	}{
		{capture.Exchange{Outcome: "failed", StatusCode: 529, Error: "overloaded_error"}, codes.Error, "overloaded_error"},
		{capture.Exchange{Outcome: "failed", StatusCode: 502}, codes.Error, "upstream returned HTTP 502"},
		{capture.Exchange{Outcome: "rejected"}, codes.Error, ""},
		{capture.Exchange{Outcome: "canceled", StatusCode: 200}, codes.Unset, ""},
	}
	for _, tc := range cases {
		s := full(tc.x, llm.Call{System: "openai"}, identity.Identity{Harness: "codex"})
		if s.Status != tc.code || s.StatusMessage != tc.message {
			t.Errorf("%+v: status %v %q", tc.x, s.Status, s.StatusMessage)
		}
		for _, kv := range s.Attributes {
			if kv.Key == "input.value" || kv.Key == "output.value" {
				t.Errorf("failed request without bodies emitted %s", kv.Key)
			}
		}
	}
}

func TestModelNamesOnlyWhenTheyDiffer(t *testing.T) {
	x := capture.Exchange{RequestedModel: "gpt-5", Outcome: "succeeded"}
	s := full(x, llm.Call{ResponseModel: "gpt-5"}, identity.Identity{})
	for _, kv := range s.Attributes {
		if kv.Key == "llm.request.model_name" || kv.Key == "llm.response.model_name" {
			t.Errorf("unexpected %s", kv.Key)
		}
		if kv.Key == "llm.model_name" && kv.Value.AsString() != "gpt-5" {
			t.Errorf("model = %s", kv.Value.AsString())
		}
	}
}

// full builds a span that records the call's whole input.
func full(x capture.Exchange, c llm.Call, id identity.Identity) Span {
	return Build(x, c, id, delta.Full(c))
}

// A span that extends an earlier one records only the delta's messages and
// tools, from index 0, says where they sit in the full input, and carries
// them as input.value instead of the request body.
func TestBuildDelta(t *testing.T) {
	x, c, id := everything()
	d := delta.Delta{
		BaseSpanID: "00f067aa0ba902b7", Offset: 3, Total: 5,
		SystemOmitted: true, ToolsOmitted: true,
		Input: []llm.Message{{Role: "user", Content: "new"}},
	}
	got := map[string]attribute.Value{}
	for _, kv := range Build(x, c, id, d).Attributes {
		got[string(kv.Key)] = kv.Value
	}
	want := map[string]attribute.Value{
		"llm.input_messages.0.message.role":    attribute.StringValue("user"),
		"llm.input_messages.0.message.content": attribute.StringValue("new"),
		"input.value":                          attribute.StringValue(`{"input_messages":[{"role":"user","content":"new"}]}`),
		"cliproxyapi.input.base_span_id":       attribute.StringValue("00f067aa0ba902b7"),
		"cliproxyapi.input_messages.offset":    attribute.IntValue(3),
		"cliproxyapi.input_messages.total":     attribute.IntValue(5),
		"cliproxyapi.input.system_omitted":     attribute.BoolValue(true),
		"cliproxyapi.input.tools_omitted":      attribute.BoolValue(true),
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k].Emit(), v.Emit())
		}
	}
	for k := range got {
		if regexp.MustCompile(`^llm\.(input_messages\.[1-9]|tools\.)`).MatchString(k) {
			t.Errorf("%s recorded; the delta has one message and no tools", k)
		}
	}
}
