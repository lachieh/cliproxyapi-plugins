// Package span turns a captured exchange into the name, attributes and
// status of an OpenInference LLM span.
//
// Attribute names follow the OpenInference semantic conventions:
// https://github.com/Arize-ai/openinference/tree/main/spec
package span

import (
	"encoding/json"
	"fmt"
	"strconv"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/capture"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/delta"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/identity"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/llm"
)

// Span is everything recorded for one exchange.
type Span struct {
	Name          string
	Attributes    []attribute.KeyValue
	Status        codes.Code
	StatusMessage string
}

// Build describes the exchange x, whose protocol-level content is c and
// whose sender is id. d is the part of c's input the span records; a span
// that extends an earlier one records its new messages instead of the
// request body.
func Build(x capture.Exchange, c llm.Call, id identity.Identity, d delta.Delta) Span {
	a := attrs{}
	a.str("openinference.span.kind", "LLM")
	a.str("llm.system", c.System)
	a.str("llm.provider", provider(x.UpstreamFormat))

	requested := first(x.RequestedModel, c.RequestModel, x.Model)
	served := first(c.ResponseModel, x.UpstreamModel)
	a.str("llm.model_name", first(served, requested))
	if served != "" && requested != "" && served != requested {
		a.str("llm.request.model_name", requested)
		a.str("llm.response.model_name", served)
	}
	a.str("llm.invocation_parameters", c.InvocationParameters)
	a.str("llm.finish_reason", c.FinishReason)

	switch {
	case d.BaseSpanID != "":
		raw, _ := json.Marshal(struct {
			Messages []llm.Message `json:"input_messages"`
		}{d.Input})
		a.str("input.value", string(raw))
		a.str("input.mime_type", "application/json")
	case len(x.Request) > 0:
		a.str("input.value", string(x.Request))
		a.str("input.mime_type", "application/json")
	}
	if len(c.OutputJSON) > 0 {
		a.str("output.value", string(c.OutputJSON))
		a.str("output.mime_type", "application/json")
	}

	for i, m := range d.Input {
		a.message("llm.input_messages."+strconv.Itoa(i)+".", m)
	}
	if d.BaseSpanID != "" {
		a.str("cliproxyapi.input.base_span_id", d.BaseSpanID)
		a.kv = append(a.kv,
			attribute.Int("cliproxyapi.input_messages.offset", d.Offset),
			attribute.Int("cliproxyapi.input_messages.total", d.Total),
			attribute.Bool("cliproxyapi.input.system_omitted", d.SystemOmitted),
			attribute.Bool("cliproxyapi.input.tools_omitted", d.ToolsOmitted),
		)
	}
	for i, m := range c.Output {
		a.message("llm.output_messages."+strconv.Itoa(i)+".", m)
	}
	for i, t := range d.Tools {
		p := "llm.tools." + strconv.Itoa(i) + ".tool."
		a.str(p+"name", t.Name)
		a.str(p+"description", t.Description)
		a.str(p+"json_schema", t.Schema)
	}
	for _, k := range tokenCounts {
		if v, ok := c.Usage[k]; ok {
			a.kv = append(a.kv, attribute.Int64("llm.token_count."+k, v))
		}
	}

	a.str("session.id", id.SessionID)
	a.str("user.id", id.User)
	a.kv = append(a.kv, attribute.StringSlice("tag.tags", []string{id.Harness}))
	a.str("metadata", metadata(x, id))

	s := Span{Name: c.Operation, Attributes: a.kv, Status: codes.Ok}
	switch {
	case x.Failed():
		s.Status = codes.Error
		s.StatusMessage = x.Error
		if s.StatusMessage == "" && x.StatusCode != 0 {
			s.StatusMessage = fmt.Sprintf("upstream returned HTTP %d", x.StatusCode)
		}
	case x.Outcome == capture.OutcomeCanceled:
		s.Status = codes.Unset
	}
	return s
}

// tokenCounts are the llm.token_count.* suffixes, in attribute order.
var tokenCounts = []string{
	"prompt", "completion", "total",
	"prompt_details.cache_read", "prompt_details.cache_write", "prompt_details.audio",
	"completion_details.reasoning", "completion_details.audio",
}

// provider maps CLIProxyAPI's upstream protocol to an OpenInference
// llm.provider. The generic OpenAI-compatible upstream ("openai") can be any
// host, so it is left unset.
func provider(upstreamFormat string) string {
	switch upstreamFormat {
	case "claude":
		return "anthropic"
	case "codex", "openai-response":
		return "openai"
	case "gemini", "gemini-cli", "gemini-interactions", "antigravity":
		return "google"
	}
	return ""
}

func metadata(x capture.Exchange, id identity.Identity) string {
	m := map[string]any{
		"harness":         id.Harness,
		"harness_version": id.HarnessVersion,
		"cwd":             id.Cwd,
		"agent_id":        id.AgentID,
		"request_id":      x.RequestID,
		"http_request_id": x.TraceID,
		"source_format":   x.SourceFormat,
		"upstream_format": x.UpstreamFormat,
		"upstream_model":  x.UpstreamModel,
		"outcome":         x.Outcome,
	}
	for k, v := range m {
		if v == "" {
			delete(m, k)
		}
	}
	m["stream"] = x.Stream
	if x.StatusCode != 0 {
		m["status_code"] = x.StatusCode
	}
	raw, _ := json.Marshal(m)
	return string(raw)
}

type attrs struct{ kv []attribute.KeyValue }

// str adds a string attribute unless it is empty.
func (a *attrs) str(key, value string) {
	if value != "" {
		a.kv = append(a.kv, attribute.String(key, value))
	}
}

func (a *attrs) message(prefix string, m llm.Message) {
	p := prefix + "message."
	a.str(p+"role", m.Role)
	a.str(p+"content", m.Content)
	a.str(p+"name", m.Name)
	a.str(p+"tool_call_id", m.ToolCallID)
	for i, tc := range m.ToolCalls {
		a.toolCall(p+"tool_calls."+strconv.Itoa(i)+".tool_call.", tc)
	}
	for i, part := range m.Contents {
		cp := p + "contents." + strconv.Itoa(i) + "."
		mc := cp + "message_content."
		a.str(mc+"type", part.Type)
		switch part.Type {
		case "tool_use":
			if part.ToolCall != nil {
				a.toolCall(cp+"tool_call.", *part.ToolCall)
			}
		case "image", "audio", "video":
			a.str(mc+part.Type+"."+part.Type+".url", part.URL)
		case "document":
			d := mc + "document.document."
			a.str(d+"url", part.URL)
			a.str(d+"content", part.Text)
			a.str(d+"mime_type", part.MimeType)
			a.str(d+"id", part.ID)
			a.str(d+"name", part.Name)
		default:
			a.str(mc+"text", part.Text)
			a.str(mc+"id", part.ID)
			a.str(mc+"signature", part.Signature)
			a.str(mc+"data", part.Data)
			a.str(mc+"encrypted_content", part.EncryptedContent)
		}
	}
}

func (a *attrs) toolCall(p string, tc llm.ToolCall) {
	a.str(p+"id", tc.ID)
	a.str(p+"function.name", tc.Name)
	a.str(p+"function.arguments", tc.Arguments)
	a.str(p+"reasoning_signature", tc.ReasoningSignature)
}

func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
