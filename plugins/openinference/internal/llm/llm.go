// Package llm reads proxied LLM requests and responses in each client
// protocol CLIProxyAPI serves, and reduces streamed responses to the final
// response a non-streaming call would have returned.
package llm

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Call is one model call, in protocol-neutral form.
type Call struct {
	// System is the OpenInference llm.system: the API shape the client speaks.
	System string
	// Operation names the span, e.g. "anthropic.messages".
	Operation string
	// RequestModel is the model named in the request body, if any.
	RequestModel string
	// InvocationParameters is the request without its messages and tools, as JSON.
	InvocationParameters string
	Input                []Message
	Tools                []Tool

	Output        []Message
	ResponseModel string
	FinishReason  string
	// Usage maps llm.token_count.* suffixes ("prompt", "prompt_details.cache_read")
	// to counts. Only counts the response reported are present.
	Usage map[string]int64
	// OutputJSON is the final response: the body, or the reduced stream.
	OutputJSON []byte
}

// Message is one chat message. A message uses Content when it is a single
// text, and Contents when it has several items or reasoning.
type Message struct {
	Role       string     `json:"role,omitempty"`
	Content    string     `json:"content,omitempty"`
	Contents   []Part     `json:"contents,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

// Part is one message content item. Type is an OpenInference
// message_content.type: text, image, audio, video, document, reasoning or tool_use.
type Part struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	// URL is the image, audio, video or document location. Inline base64
	// data is not recorded here; it stays in input.value.
	URL      string `json:"url,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	// Name is a document's file name or title.
	Name string `json:"name,omitempty"`
	// ID, Signature, Data and EncryptedContent carry reasoning replay state.
	ID               string `json:"id,omitempty"`
	Signature        string `json:"signature,omitempty"`
	Data             string `json:"data,omitempty"`
	EncryptedContent string `json:"encrypted_content,omitempty"`
	// ToolCall is set for tool_use items.
	ToolCall *ToolCall `json:"tool_call,omitempty"`
}

type ToolCall struct {
	ID                 string `json:"id,omitempty"`
	Name               string `json:"name,omitempty"`
	Arguments          string `json:"arguments,omitempty"`
	ReasoningSignature string `json:"reasoning_signature,omitempty"`
}

// Tool is a tool advertised to the model. Schema is the provider-native definition.
type Tool struct {
	Name        string
	Description string
	Schema      string
}

// Client protocols, as CLIProxyAPI names them.
const (
	FormatOpenAIChat      = "openai"
	FormatOpenAIResponses = "openai-response"
	FormatClaude          = "claude"
	FormatGemini          = "gemini"
)

// Parse reads a request and its response (the body, or for streams the SSE
// stream as sent to the client). Either may be empty or malformed; Parse
// records what it can, so a failed request still yields its input.
func Parse(sourceFormat string, request, response []byte, stream bool) Call {
	var p protocol
	switch sourceFormat {
	case FormatOpenAIChat:
		p = openAIChat{}
	case FormatOpenAIResponses:
		p = openAIResponses{}
	case FormatClaude:
		p = anthropic{}
	case FormatGemini:
		p = gemini{}
	default:
		return Call{System: sourceFormat, Operation: sourceFormat}
	}
	c := Call{System: p.system(), Operation: p.operation()}
	if len(request) > 0 && json.Valid(request) {
		p.parseRequest(request, &c)
	}
	if len(response) == 0 {
		return c
	}
	body := response
	if stream {
		body = p.reduceStream(sseEvents(response))
	}
	if len(body) > 0 && json.Valid(body) {
		c.OutputJSON = body
		p.parseResponse(body, &c)
	}
	return c
}

type protocol interface {
	system() string
	operation() string
	parseRequest(body []byte, c *Call)
	parseResponse(body []byte, c *Call)
	reduceStream(events [][]byte) []byte
}

// invocationParameters returns the request without the given message and tool keys.
func invocationParameters(body []byte, drop ...string) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return ""
	}
	for _, k := range drop {
		delete(m, k)
	}
	out, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	return string(out)
}

// messageBuilder collects a message's items in order and settles whether
// they are recorded as content or contents.
type messageBuilder struct {
	msg   Message
	parts []Part
}

func (b *messageBuilder) text(s string) {
	if s != "" {
		b.parts = append(b.parts, Part{Type: "text", Text: s})
	}
}

func (b *messageBuilder) part(p Part) { b.parts = append(b.parts, p) }

func (b *messageBuilder) toolCall(tc ToolCall) {
	b.msg.ToolCalls = append(b.msg.ToolCalls, tc)
	b.parts = append(b.parts, Part{Type: "tool_use", ToolCall: &tc})
}

func (b *messageBuilder) empty() bool { return len(b.parts) == 0 && b.msg.ToolCallID == "" }

// build returns the message. A lone text item becomes message.content;
// otherwise the items, including tool_use items for their order, become
// message.contents. Tool calls are always in message.tool_calls too.
func (b *messageBuilder) build() Message {
	m := b.msg
	var others []Part
	for _, p := range b.parts {
		if p.Type != "tool_use" {
			others = append(others, p)
		}
	}
	switch {
	case len(others) == 0:
	case len(others) == 1 && others[0].Type == "text":
		m.Content = others[0].Text
	default:
		m.Contents = b.parts
	}
	return m
}

// mediaType maps a MIME type to an OpenInference content type.
func mediaType(mime string) string {
	switch {
	case strings.HasPrefix(mime, "image/"):
		return "image"
	case strings.HasPrefix(mime, "audio/"):
		return "audio"
	case strings.HasPrefix(mime, "video/"):
		return "video"
	default:
		return "document"
	}
}

// location returns url unless it is inline data, which stays in input.value.
func location(url string) string {
	if strings.HasPrefix(url, "data:") {
		return ""
	}
	return url
}

// str reads a JSON string, or returns other JSON values verbatim.
func str(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// arguments renders tool call arguments as a JSON string.
func arguments(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		return str(raw)
	}
	return string(raw)
}

func setCount(u map[string]int64, key string, v *int64) {
	if v != nil {
		u[key] = *v
	}
}

// finishUsage fills total from its parts when the response omitted it.
func finishUsage(u map[string]int64) map[string]int64 {
	if len(u) == 0 {
		return nil
	}
	if _, ok := u["total"]; !ok {
		p, okP := u["prompt"]
		c, okC := u["completion"]
		if okP || okC {
			u["total"] = p + c
		}
	}
	return u
}

// sseEvents returns the data payload of each event in an SSE stream.
func sseEvents(stream []byte) [][]byte {
	var events [][]byte
	for _, frame := range bytes.Split(stream, []byte("\n\n")) {
		var data [][]byte
		for _, line := range bytes.Split(frame, []byte("\n")) {
			line = bytes.TrimRight(line, "\r")
			if v, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				data = append(data, bytes.TrimPrefix(v, []byte(" ")))
			}
		}
		if len(data) == 0 {
			continue
		}
		payload := bytes.TrimSpace(bytes.Join(data, []byte("\n")))
		if len(payload) == 0 || string(payload) == "[DONE]" {
			continue
		}
		events = append(events, payload)
	}
	return events
}
