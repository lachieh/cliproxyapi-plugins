package llm

import (
	"bytes"
	"encoding/json"
	"sort"
)

// anthropic is the Anthropic Messages protocol (/v1/messages).
type anthropic struct{}

func (anthropic) system() string    { return "anthropic" }
func (anthropic) operation() string { return "anthropic.messages" }

type anthropicBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	Thinking  string          `json:"thinking"`
	Signature string          `json:"signature"`
	Data      string          `json:"data"`
	Title     string          `json:"title"`
	Source    struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		URL       string `json:"url"`
		Data      string `json:"data"`
		FileID    string `json:"file_id"`
	} `json:"source"`
}

// anthropicBlocks reads content that is either a string or a block list.
func anthropicBlocks(raw json.RawMessage) []anthropicBlock {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}
	if raw[0] == '"' {
		return []anthropicBlock{{Type: "text", Text: str(raw)}}
	}
	var blocks []anthropicBlock
	_ = json.Unmarshal(raw, &blocks)
	return blocks
}

// anthropicMessages converts one Messages-API message into OpenInference
// messages. Each tool_result block becomes its own tool message, as
// OpenInference records tool results.
func anthropicMessages(role string, content json.RawMessage) []Message {
	b := messageBuilder{msg: Message{Role: role}}
	var results []Message
	for _, blk := range anthropicBlocks(content) {
		switch blk.Type {
		case "tool_result":
			tb := messageBuilder{msg: Message{Role: "tool", ToolCallID: blk.ToolUseID}}
			for _, inner := range anthropicBlocks(blk.Content) {
				anthropicPart(&tb, inner)
			}
			results = append(results, tb.build())
		default:
			anthropicPart(&b, blk)
		}
	}
	var out []Message
	out = append(out, results...)
	if !b.empty() || len(results) == 0 {
		out = append(out, b.build())
	}
	return out
}

func anthropicPart(b *messageBuilder, blk anthropicBlock) {
	switch blk.Type {
	case "text":
		b.text(blk.Text)
	case "image":
		b.part(Part{Type: "image", URL: location(blk.Source.URL), MimeType: blk.Source.MediaType})
	case "document":
		p := Part{Type: "document", URL: location(blk.Source.URL), MimeType: blk.Source.MediaType, Name: blk.Title, ID: blk.Source.FileID}
		if blk.Source.Type == "text" {
			p.Text = blk.Source.Data
		}
		b.part(p)
	case "tool_use", "server_tool_use", "mcp_tool_use":
		b.toolCall(ToolCall{ID: blk.ID, Name: blk.Name, Arguments: arguments(blk.Input)})
	case "thinking":
		b.part(Part{Type: "reasoning", Text: blk.Thinking, Signature: blk.Signature})
	case "redacted_thinking":
		b.part(Part{Type: "reasoning", Data: blk.Data})
	}
}

func (anthropic) parseRequest(body []byte, c *Call) {
	var req struct {
		Model    string          `json:"model"`
		System   json.RawMessage `json:"system"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Tools []json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(body, &req) != nil {
		return
	}
	c.RequestModel = req.Model
	c.InvocationParameters = invocationParameters(body, "system", "messages", "tools")
	if len(bytes.TrimSpace(req.System)) > 0 {
		c.Input = append(c.Input, anthropicMessages("system", req.System)...)
	}
	for _, m := range req.Messages {
		c.Input = append(c.Input, anthropicMessages(m.Role, m.Content)...)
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

type anthropicUsage struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
}

func (anthropic) parseResponse(body []byte, c *Call) {
	var resp struct {
		Model      string          `json:"model"`
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		StopReason string          `json:"stop_reason"`
		Usage      *anthropicUsage `json:"usage"`
	}
	if json.Unmarshal(body, &resp) != nil {
		return
	}
	c.ResponseModel = resp.Model
	c.FinishReason = resp.StopReason
	c.Output = anthropicMessages(firstNonEmptyString(resp.Role, "assistant"), resp.Content)
	if u := resp.Usage; u != nil {
		m := map[string]int64{}
		setCount(m, "completion", u.OutputTokens)
		setCount(m, "prompt_details.cache_read", u.CacheReadInputTokens)
		setCount(m, "prompt_details.cache_write", u.CacheCreationInputTokens)
		// Anthropic's input_tokens excludes cached tokens; OpenInference's
		// prompt count includes them.
		if u.InputTokens != nil || u.CacheReadInputTokens != nil || u.CacheCreationInputTokens != nil {
			var p int64
			for _, v := range []*int64{u.InputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens} {
				if v != nil {
					p += *v
				}
			}
			m["prompt"] = p
		}
		c.Usage = finishUsage(m)
	}
}

// reduceStream rebuilds a message object from Messages stream events.
func (anthropic) reduceStream(events [][]byte) []byte {
	var (
		message map[string]json.RawMessage
		blocks  = map[int]map[string]any{}
		partial = map[int]*bytes.Buffer{}
		usage   = map[string]json.RawMessage{}
		delta   = map[string]json.RawMessage{}
	)
	for _, ev := range events {
		var e struct {
			Type         string                     `json:"type"`
			Index        int                        `json:"index"`
			Message      map[string]json.RawMessage `json:"message"`
			ContentBlock map[string]any             `json:"content_block"`
			Delta        map[string]json.RawMessage `json:"delta"`
			Usage        map[string]json.RawMessage `json:"usage"`
		}
		if json.Unmarshal(ev, &e) != nil {
			continue
		}
		switch e.Type {
		case "message_start":
			message = e.Message
			var u map[string]json.RawMessage
			if json.Unmarshal(message["usage"], &u) == nil {
				for k, v := range u {
					usage[k] = v
				}
			}
		case "content_block_start":
			blocks[e.Index] = e.ContentBlock
		case "content_block_delta":
			blk := blocks[e.Index]
			if blk == nil {
				blk = map[string]any{}
				blocks[e.Index] = blk
			}
			switch str(e.Delta["type"]) {
			case "text_delta":
				blk["text"] = asString(blk["text"]) + str(e.Delta["text"])
			case "thinking_delta":
				blk["thinking"] = asString(blk["thinking"]) + str(e.Delta["thinking"])
			case "signature_delta":
				blk["signature"] = asString(blk["signature"]) + str(e.Delta["signature"])
			case "input_json_delta":
				if partial[e.Index] == nil {
					partial[e.Index] = &bytes.Buffer{}
				}
				partial[e.Index].WriteString(str(e.Delta["partial_json"]))
			}
		case "message_delta":
			for k, v := range e.Delta {
				delta[k] = v
			}
			for k, v := range e.Usage {
				if string(v) != "null" {
					usage[k] = v
				}
			}
		}
	}
	if message == nil && len(blocks) == 0 {
		return nil
	}
	if message == nil {
		message = map[string]json.RawMessage{}
	}
	indexes := make([]int, 0, len(blocks))
	for i := range blocks {
		indexes = append(indexes, i)
	}
	sort.Ints(indexes)
	content := make([]map[string]any, 0, len(indexes))
	for _, i := range indexes {
		blk := blocks[i]
		if buf := partial[i]; buf != nil {
			if json.Valid(buf.Bytes()) {
				blk["input"] = json.RawMessage(buf.Bytes())
			} else {
				blk["input"] = buf.String()
			}
		}
		content = append(content, blk)
	}
	message["content"], _ = json.Marshal(content)
	for k, v := range delta {
		message[k] = v
	}
	if len(usage) > 0 {
		message["usage"], _ = json.Marshal(usage)
	}
	raw, _ := json.Marshal(message)
	return raw
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}
