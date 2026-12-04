package llm

import (
	"encoding/json"
	"sort"
	"strings"
)

// openAIChat is the OpenAI Chat Completions protocol (/v1/chat/completions).
type openAIChat struct{}

func (openAIChat) system() string    { return "openai" }
func (openAIChat) operation() string { return "openai.chat.completions" }

type chatToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

type chatMessage struct {
	Role             string          `json:"role"`
	Content          json.RawMessage `json:"content"`
	Name             string          `json:"name"`
	ToolCalls        []chatToolCall  `json:"tool_calls"`
	ToolCallID       string          `json:"tool_call_id"`
	ReasoningContent string          `json:"reasoning_content"`
	Reasoning        string          `json:"reasoning"`
	Refusal          string          `json:"refusal"`
}

func (openAIChat) parseRequest(body []byte, c *Call) {
	var req struct {
		Model    string            `json:"model"`
		Messages []chatMessage     `json:"messages"`
		Tools    []json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(body, &req) != nil {
		return
	}
	c.RequestModel = req.Model
	c.InvocationParameters = invocationParameters(body, "messages", "tools")
	for _, m := range req.Messages {
		c.Input = append(c.Input, chatMessageOut(m))
	}
	for _, raw := range req.Tools {
		var t struct {
			Type     string `json:"type"`
			Function struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"function"`
			Custom struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"custom"`
		}
		_ = json.Unmarshal(raw, &t)
		tool := Tool{Name: t.Function.Name, Description: t.Function.Description, Schema: string(raw)}
		if t.Type == "custom" {
			tool.Name, tool.Description = t.Custom.Name, t.Custom.Description
		}
		c.Tools = append(c.Tools, tool)
	}
}

func chatMessageOut(m chatMessage) Message {
	b := messageBuilder{msg: Message{Role: m.Role, ToolCallID: m.ToolCallID, Name: m.Name}}
	if r := firstNonEmptyString(m.ReasoningContent, m.Reasoning); r != "" {
		b.part(Part{Type: "reasoning", Text: r})
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Refusal  string `json:"refusal"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
		InputAudio struct {
			Format string `json:"format"`
		} `json:"input_audio"`
		File struct {
			Filename string `json:"filename"`
			FileID   string `json:"file_id"`
		} `json:"file"`
	}
	if text := str(m.Content); len(m.Content) > 0 && m.Content[0] == '"' {
		b.text(text)
	} else if json.Unmarshal(m.Content, &parts) == nil {
		for _, p := range parts {
			switch p.Type {
			case "text":
				b.text(p.Text)
			case "refusal":
				b.text(p.Refusal)
			case "image_url":
				b.part(Part{Type: "image", URL: location(p.ImageURL.URL)})
			case "input_audio":
				b.part(Part{Type: "audio", MimeType: "audio/" + p.InputAudio.Format})
			case "file":
				b.part(Part{Type: "document", Name: p.File.Filename, ID: p.File.FileID})
			}
		}
	}
	b.text(m.Refusal)
	for _, tc := range m.ToolCalls {
		b.toolCall(ToolCall{ID: tc.ID, Name: tc.Function.Name, Arguments: arguments(tc.Function.Arguments)})
	}
	return b.build()
}

type chatUsage struct {
	PromptTokens        *int64 `json:"prompt_tokens"`
	CompletionTokens    *int64 `json:"completion_tokens"`
	TotalTokens         *int64 `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens     *int64 `json:"cached_tokens"`
		CacheWriteTokens *int64 `json:"cache_write_tokens"`
		AudioTokens      *int64 `json:"audio_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails struct {
		ReasoningTokens *int64 `json:"reasoning_tokens"`
		AudioTokens     *int64 `json:"audio_tokens"`
	} `json:"completion_tokens_details"`
}

func (openAIChat) parseResponse(body []byte, c *Call) {
	var resp struct {
		Model   string `json:"model"`
		Choices []struct {
			Message      chatMessage `json:"message"`
			FinishReason string      `json:"finish_reason"`
		} `json:"choices"`
		Usage *chatUsage `json:"usage"`
	}
	if json.Unmarshal(body, &resp) != nil {
		return
	}
	c.ResponseModel = resp.Model
	for i, ch := range resp.Choices {
		if ch.Message.Role == "" {
			ch.Message.Role = "assistant"
		}
		c.Output = append(c.Output, chatMessageOut(ch.Message))
		if i == 0 {
			c.FinishReason = ch.FinishReason
		}
	}
	if u := resp.Usage; u != nil {
		m := map[string]int64{}
		setCount(m, "prompt", u.PromptTokens)
		setCount(m, "completion", u.CompletionTokens)
		setCount(m, "total", u.TotalTokens)
		setCount(m, "prompt_details.cache_read", u.PromptTokensDetails.CachedTokens)
		setCount(m, "prompt_details.cache_write", u.PromptTokensDetails.CacheWriteTokens)
		setCount(m, "prompt_details.audio", u.PromptTokensDetails.AudioTokens)
		setCount(m, "completion_details.reasoning", u.CompletionTokensDetails.ReasoningTokens)
		setCount(m, "completion_details.audio", u.CompletionTokensDetails.AudioTokens)
		c.Usage = finishUsage(m)
	}
}

// reduceStream rebuilds a chat.completion object from chat.completion.chunk events.
func (openAIChat) reduceStream(events [][]byte) []byte {
	type toolAcc struct {
		ID, Type, Name string
		Args           strings.Builder
	}
	type choiceAcc struct {
		Role, FinishReason     string
		Content, Reasoning     strings.Builder
		Refusal                strings.Builder
		tools                  map[int]*toolAcc
		toolOrder              []int
		sawContent, sawRefusal bool
	}
	var (
		id, model string
		created   json.RawMessage
		usage     json.RawMessage
		choices   = map[int]*choiceAcc{}
		seen      bool
	)
	for _, ev := range events {
		var chunk struct {
			ID      string          `json:"id"`
			Model   string          `json:"model"`
			Created json.RawMessage `json:"created"`
			Usage   json.RawMessage `json:"usage"`
			Choices []struct {
				Index int `json:"index"`
				Delta struct {
					Role             string         `json:"role"`
					Content          *string        `json:"content"`
					ReasoningContent string         `json:"reasoning_content"`
					Reasoning        string         `json:"reasoning"`
					Refusal          *string        `json:"refusal"`
					ToolCalls        []chatToolCall `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
		}
		if json.Unmarshal(ev, &chunk) != nil {
			continue
		}
		seen = true
		id = firstNonEmptyString(id, chunk.ID)
		if chunk.Model != "" {
			model = chunk.Model
		}
		if len(created) == 0 {
			created = chunk.Created
		}
		if len(chunk.Usage) > 0 && string(chunk.Usage) != "null" {
			usage = chunk.Usage
		}
		for _, ch := range chunk.Choices {
			acc := choices[ch.Index]
			if acc == nil {
				acc = &choiceAcc{tools: map[int]*toolAcc{}}
				choices[ch.Index] = acc
			}
			d := ch.Delta
			if d.Role != "" {
				acc.Role = d.Role
			}
			if d.Content != nil {
				acc.sawContent = true
				acc.Content.WriteString(*d.Content)
			}
			if d.Refusal != nil {
				acc.sawRefusal = true
				acc.Refusal.WriteString(*d.Refusal)
			}
			acc.Reasoning.WriteString(d.ReasoningContent)
			acc.Reasoning.WriteString(d.Reasoning)
			for _, tc := range d.ToolCalls {
				t := acc.tools[tc.Index]
				if t == nil {
					t = &toolAcc{Type: "function"}
					acc.tools[tc.Index] = t
					acc.toolOrder = append(acc.toolOrder, tc.Index)
				}
				if tc.ID != "" {
					t.ID = tc.ID
				}
				if tc.Type != "" {
					t.Type = tc.Type
				}
				if tc.Function.Name != "" {
					t.Name = tc.Function.Name
				}
				t.Args.WriteString(str(tc.Function.Arguments))
			}
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				acc.FinishReason = *ch.FinishReason
			}
		}
	}
	if !seen {
		return nil
	}
	type outTool struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	type outChoice struct {
		Index   int `json:"index"`
		Message struct {
			Role             string    `json:"role"`
			Content          *string   `json:"content"`
			Refusal          *string   `json:"refusal,omitempty"`
			ReasoningContent string    `json:"reasoning_content,omitempty"`
			ToolCalls        []outTool `json:"tool_calls,omitempty"`
		} `json:"message"`
		FinishReason *string `json:"finish_reason"`
	}
	indexes := make([]int, 0, len(choices))
	for i := range choices {
		indexes = append(indexes, i)
	}
	sort.Ints(indexes)
	out := struct {
		ID      string          `json:"id,omitempty"`
		Object  string          `json:"object"`
		Created json.RawMessage `json:"created,omitempty"`
		Model   string          `json:"model,omitempty"`
		Choices []outChoice     `json:"choices"`
		Usage   json.RawMessage `json:"usage,omitempty"`
	}{ID: id, Object: "chat.completion", Created: created, Model: model, Usage: usage, Choices: []outChoice{}}
	for _, i := range indexes {
		acc := choices[i]
		var oc outChoice
		oc.Index = i
		oc.Message.Role = firstNonEmptyString(acc.Role, "assistant")
		if acc.sawContent {
			s := acc.Content.String()
			oc.Message.Content = &s
		}
		if acc.sawRefusal {
			s := acc.Refusal.String()
			oc.Message.Refusal = &s
		}
		oc.Message.ReasoningContent = acc.Reasoning.String()
		for _, ti := range acc.toolOrder {
			t := acc.tools[ti]
			var ot outTool
			ot.ID, ot.Type = t.ID, t.Type
			ot.Function.Name, ot.Function.Arguments = t.Name, t.Args.String()
			oc.Message.ToolCalls = append(oc.Message.ToolCalls, ot)
		}
		if acc.FinishReason != "" {
			fr := acc.FinishReason
			oc.FinishReason = &fr
		}
		out.Choices = append(out.Choices, oc)
	}
	raw, _ := json.Marshal(out)
	return raw
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
