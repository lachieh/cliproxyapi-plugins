package llm

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
)

// openAIResponses is the OpenAI Responses protocol (/v1/responses), which
// Codex speaks over HTTP and WebSocket.
type openAIResponses struct{}

func (openAIResponses) system() string    { return "openai" }
func (openAIResponses) operation() string { return "openai.responses" }

type responsesItem struct {
	Type             string                  `json:"type"`
	ID               string                  `json:"id"`
	Role             string                  `json:"role"`
	Content          json.RawMessage         `json:"content"`
	CallID           string                  `json:"call_id"`
	Name             string                  `json:"name"`
	Arguments        json.RawMessage         `json:"arguments"`
	Input            json.RawMessage         `json:"input"`
	Action           json.RawMessage         `json:"action"`
	Output           json.RawMessage         `json:"output"`
	Summary          []struct{ Text string } `json:"summary"`
	EncryptedContent string                  `json:"encrypted_content"`
}

type responsesPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Refusal  string `json:"refusal"`
	ImageURL string `json:"image_url"`
	FileID   string `json:"file_id"`
	FileURL  string `json:"file_url"`
	Filename string `json:"filename"`
}

// responsesMessages converts Responses items into messages. Consecutive
// assistant-side items (reasoning, tool calls, assistant text) form one
// assistant message; each tool output is its own tool message.
func responsesMessages(items []responsesItem) []Message {
	var out []Message
	var cur *messageBuilder
	flush := func() {
		if cur != nil && !cur.empty() {
			out = append(out, cur.build())
		}
		cur = nil
	}
	assistant := func() *messageBuilder {
		if cur == nil || cur.msg.Role != "assistant" {
			flush()
			cur = &messageBuilder{msg: Message{Role: "assistant"}}
		}
		return cur
	}
	for _, it := range items {
		typ := it.Type
		if typ == "" && it.Role != "" {
			typ = "message"
		}
		switch typ {
		case "message":
			var b *messageBuilder
			if it.Role == "assistant" {
				b = assistant()
			} else {
				flush()
				b = &messageBuilder{msg: Message{Role: it.Role}}
				cur = b
			}
			responsesContent(b, it.Content)
		case "reasoning":
			var text []string
			for _, s := range it.Summary {
				text = append(text, s.Text)
			}
			assistant().part(Part{Type: "reasoning", ID: it.ID, Text: strings.Join(text, "\n"), EncryptedContent: it.EncryptedContent})
		case "function_call":
			assistant().toolCall(ToolCall{ID: it.CallID, Name: it.Name, Arguments: arguments(it.Arguments)})
		case "custom_tool_call":
			assistant().toolCall(ToolCall{ID: it.CallID, Name: it.Name, Arguments: str(it.Input)})
		case "local_shell_call":
			assistant().toolCall(ToolCall{ID: firstNonEmptyString(it.CallID, it.ID), Name: "local_shell", Arguments: arguments(it.Action)})
		case "function_call_output", "custom_tool_call_output", "local_shell_call_output":
			flush()
			b := &messageBuilder{msg: Message{Role: "tool", ToolCallID: firstNonEmptyString(it.CallID, it.ID)}}
			if raw := bytes.TrimSpace(it.Output); len(raw) > 0 && raw[0] == '[' {
				responsesContent(b, raw)
			} else {
				b.text(str(raw))
			}
			out = append(out, b.build())
		}
	}
	flush()
	return out
}

func responsesContent(b *messageBuilder, raw json.RawMessage) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return
	}
	if raw[0] == '"' {
		b.text(str(raw))
		return
	}
	var parts []responsesPart
	if json.Unmarshal(raw, &parts) != nil {
		return
	}
	for _, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text", "summary_text":
			b.text(p.Text)
		case "refusal":
			b.text(p.Refusal)
		case "input_image":
			b.part(Part{Type: "image", URL: location(p.ImageURL), ID: p.FileID})
		case "input_file":
			b.part(Part{Type: "document", URL: location(p.FileURL), Name: p.Filename, ID: p.FileID})
		}
	}
}

func (openAIResponses) parseRequest(body []byte, c *Call) {
	var req struct {
		Model        string            `json:"model"`
		Instructions json.RawMessage   `json:"instructions"`
		Input        json.RawMessage   `json:"input"`
		Tools        []json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(body, &req) != nil {
		return
	}
	c.RequestModel = req.Model
	c.InvocationParameters = invocationParameters(body, "instructions", "input", "tools")
	if s := str(req.Instructions); s != "" {
		c.Input = append(c.Input, Message{Role: "system", Content: s})
	}
	input := bytes.TrimSpace(req.Input)
	if len(input) > 0 && input[0] == '"' {
		c.Input = append(c.Input, Message{Role: "user", Content: str(input)})
	} else {
		var items []responsesItem
		_ = json.Unmarshal(input, &items)
		c.Input = append(c.Input, responsesMessages(items)...)
	}
	for _, raw := range req.Tools {
		var t struct {
			Type        string `json:"type"`
			Name        string `json:"name"`
			Description string `json:"description"`
		}
		_ = json.Unmarshal(raw, &t)
		c.Tools = append(c.Tools, Tool{Name: firstNonEmptyString(t.Name, t.Type), Description: t.Description, Schema: string(raw)})
	}
}

func (openAIResponses) parseResponse(body []byte, c *Call) {
	var resp struct {
		Model             string          `json:"model"`
		Status            string          `json:"status"`
		Output            []responsesItem `json:"output"`
		IncompleteDetails struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Usage *struct {
			InputTokens        *int64 `json:"input_tokens"`
			OutputTokens       *int64 `json:"output_tokens"`
			TotalTokens        *int64 `json:"total_tokens"`
			InputTokensDetails struct {
				CachedTokens     *int64 `json:"cached_tokens"`
				CacheWriteTokens *int64 `json:"cache_write_tokens"`
			} `json:"input_tokens_details"`
			OutputTokensDetails struct {
				ReasoningTokens *int64 `json:"reasoning_tokens"`
			} `json:"output_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &resp) != nil {
		return
	}
	c.ResponseModel = resp.Model
	c.FinishReason = firstNonEmptyString(resp.IncompleteDetails.Reason, resp.Status)
	c.Output = responsesMessages(resp.Output)
	if u := resp.Usage; u != nil {
		m := map[string]int64{}
		setCount(m, "prompt", u.InputTokens)
		setCount(m, "completion", u.OutputTokens)
		setCount(m, "total", u.TotalTokens)
		setCount(m, "prompt_details.cache_read", u.InputTokensDetails.CachedTokens)
		setCount(m, "prompt_details.cache_write", u.InputTokensDetails.CacheWriteTokens)
		setCount(m, "completion_details.reasoning", u.OutputTokensDetails.ReasoningTokens)
		c.Usage = finishUsage(m)
	}
}

// reduceStream returns the response object from the terminal event
// (response.completed, response.incomplete or response.failed). A stream cut
// short has none, so its response is rebuilt from the finished output items,
// or failing that from the text deltas.
func (openAIResponses) reduceStream(events [][]byte) []byte {
	var (
		base   map[string]json.RawMessage
		items  = map[int]json.RawMessage{}
		text   strings.Builder
		sawAny bool
	)
	for _, ev := range events {
		var e struct {
			Type        string          `json:"type"`
			Response    json.RawMessage `json:"response"`
			OutputIndex int             `json:"output_index"`
			Item        json.RawMessage `json:"item"`
			Delta       string          `json:"delta"`
		}
		if json.Unmarshal(ev, &e) != nil {
			continue
		}
		sawAny = true
		switch e.Type {
		case "response.completed", "response.incomplete", "response.failed":
			if len(e.Response) > 0 {
				return e.Response
			}
		case "response.created", "response.in_progress":
			_ = json.Unmarshal(e.Response, &base)
		case "response.output_item.done":
			items[e.OutputIndex] = e.Item
		case "response.output_text.delta":
			text.WriteString(e.Delta)
		}
	}
	if !sawAny {
		return nil
	}
	if base == nil {
		base = map[string]json.RawMessage{}
	}
	var output []json.RawMessage
	if len(items) > 0 {
		indexes := make([]int, 0, len(items))
		for i := range items {
			indexes = append(indexes, i)
		}
		sort.Ints(indexes)
		for _, i := range indexes {
			output = append(output, items[i])
		}
	} else if text.Len() > 0 {
		msg, _ := json.Marshal(map[string]any{
			"type": "message", "role": "assistant",
			"content": []map[string]string{{"type": "output_text", "text": text.String()}},
		})
		output = append(output, msg)
	}
	base["output"], _ = json.Marshal(output)
	base["status"], _ = json.Marshal("incomplete")
	raw, _ := json.Marshal(base)
	return raw
}
