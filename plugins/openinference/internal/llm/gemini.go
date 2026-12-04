package llm

import (
	"bytes"
	"encoding/json"
	"sort"
)

// gemini is the Gemini generateContent / streamGenerateContent protocol.
type gemini struct{}

func (gemini) system() string    { return "google" }
func (gemini) operation() string { return "google.generate_content" }

type geminiPart struct {
	Text             string `json:"text"`
	Thought          bool   `json:"thought"`
	ThoughtSignature string `json:"thoughtSignature"`
	InlineData       *struct {
		MimeType string `json:"mimeType"`
	} `json:"inlineData"`
	FileData *struct {
		MimeType string `json:"mimeType"`
		FileURI  string `json:"fileUri"`
	} `json:"fileData"`
	FunctionCall *struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"functionCall"`
	FunctionResponse *struct {
		ID       string          `json:"id"`
		Name     string          `json:"name"`
		Response json.RawMessage `json:"response"`
	} `json:"functionResponse"`
}

type geminiContent struct {
	Role  string       `json:"role"`
	Parts []geminiPart `json:"parts"`
}

// geminiMessages converts one Content into messages. Function responses
// become their own tool messages.
func geminiMessages(role string, parts []geminiPart) []Message {
	b := messageBuilder{msg: Message{Role: role}}
	var results []Message
	for _, p := range parts {
		switch {
		case p.FunctionResponse != nil:
			fr := p.FunctionResponse
			results = append(results, Message{Role: "tool", Name: fr.Name, ToolCallID: fr.ID, Content: string(bytes.TrimSpace(fr.Response))})
		case p.FunctionCall != nil:
			fc := p.FunctionCall
			b.toolCall(ToolCall{ID: fc.ID, Name: fc.Name, Arguments: arguments(fc.Args), ReasoningSignature: p.ThoughtSignature})
		case p.Thought:
			b.part(Part{Type: "reasoning", Text: p.Text, Signature: p.ThoughtSignature})
		case p.InlineData != nil:
			b.part(Part{Type: mediaType(p.InlineData.MimeType), MimeType: p.InlineData.MimeType})
		case p.FileData != nil:
			b.part(Part{Type: mediaType(p.FileData.MimeType), MimeType: p.FileData.MimeType, URL: p.FileData.FileURI})
		case p.Text != "":
			if p.ThoughtSignature != "" {
				b.part(Part{Type: "text", Text: p.Text, Signature: p.ThoughtSignature})
			} else {
				b.text(p.Text)
			}
		}
	}
	var out []Message
	if !b.empty() || len(results) == 0 {
		out = append(out, b.build())
	}
	return append(out, results...)
}

// geminiUnwrap returns the inner object of the Gemini CLI's envelope
// ({"request": ...} or {"response": ...}), or body unchanged.
func geminiUnwrap(body []byte, key string) []byte {
	var env map[string]json.RawMessage
	if json.Unmarshal(body, &env) != nil {
		return body
	}
	if inner, ok := env[key]; ok && len(env["contents"]) == 0 && len(env["candidates"]) == 0 {
		if inner = bytes.TrimSpace(inner); len(inner) > 0 && inner[0] == '{' {
			return inner
		}
	}
	return body
}

func (gemini) parseRequest(body []byte, c *Call) {
	var envelope struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &envelope)
	body = geminiUnwrap(body, "request")
	var req struct {
		Contents          []geminiContent   `json:"contents"`
		SystemInstruction *geminiContent    `json:"systemInstruction"`
		Tools             []json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(body, &req) != nil {
		return
	}
	c.RequestModel = envelope.Model
	c.InvocationParameters = invocationParameters(body, "contents", "systemInstruction", "tools")
	if si := req.SystemInstruction; si != nil {
		c.Input = append(c.Input, geminiMessages("system", si.Parts)...)
	}
	for _, ct := range req.Contents {
		c.Input = append(c.Input, geminiMessages(firstNonEmptyString(ct.Role, "user"), ct.Parts)...)
	}
	for _, raw := range req.Tools {
		var t struct {
			FunctionDeclarations []json.RawMessage `json:"functionDeclarations"`
		}
		_ = json.Unmarshal(raw, &t)
		if len(t.FunctionDeclarations) == 0 {
			// A built-in tool such as {"googleSearch": {}}: name it by its key.
			var m map[string]json.RawMessage
			_ = json.Unmarshal(raw, &m)
			for k := range m {
				c.Tools = append(c.Tools, Tool{Name: k, Schema: string(raw)})
			}
			continue
		}
		for _, fd := range t.FunctionDeclarations {
			var d struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			}
			_ = json.Unmarshal(fd, &d)
			c.Tools = append(c.Tools, Tool{Name: d.Name, Description: d.Description, Schema: string(fd)})
		}
	}
}

type geminiResponse struct {
	Candidates []struct {
		Index        int           `json:"index"`
		Content      geminiContent `json:"content"`
		FinishReason string        `json:"finishReason"`
	} `json:"candidates"`
	UsageMetadata *struct {
		PromptTokenCount        *int64 `json:"promptTokenCount"`
		CandidatesTokenCount    *int64 `json:"candidatesTokenCount"`
		TotalTokenCount         *int64 `json:"totalTokenCount"`
		CachedContentTokenCount *int64 `json:"cachedContentTokenCount"`
		ThoughtsTokenCount      *int64 `json:"thoughtsTokenCount"`
	} `json:"usageMetadata"`
	ModelVersion string `json:"modelVersion"`
}

func (gemini) parseResponse(body []byte, c *Call) {
	var resp geminiResponse
	if json.Unmarshal(geminiUnwrap(body, "response"), &resp) != nil {
		return
	}
	c.ResponseModel = resp.ModelVersion
	for i, cand := range resp.Candidates {
		c.Output = append(c.Output, geminiMessages(firstNonEmptyString(cand.Content.Role, "model"), cand.Content.Parts)...)
		if i == 0 {
			c.FinishReason = cand.FinishReason
		}
	}
	if u := resp.UsageMetadata; u != nil {
		m := map[string]int64{}
		setCount(m, "prompt", u.PromptTokenCount)
		setCount(m, "total", u.TotalTokenCount)
		setCount(m, "prompt_details.cache_read", u.CachedContentTokenCount)
		setCount(m, "completion_details.reasoning", u.ThoughtsTokenCount)
		// candidatesTokenCount excludes thinking; the completion count includes it.
		if u.CandidatesTokenCount != nil || u.ThoughtsTokenCount != nil {
			var n int64
			for _, v := range []*int64{u.CandidatesTokenCount, u.ThoughtsTokenCount} {
				if v != nil {
					n += *v
				}
			}
			m["completion"] = n
		}
		c.Usage = finishUsage(m)
	}
}

// reduceStream merges streamed GenerateContentResponse chunks into one,
// joining adjacent text of the same kind within each candidate.
func (gemini) reduceStream(events [][]byte) []byte {
	type candidate struct {
		Index        int                          `json:"index"`
		Role         string                       `json:"-"`
		Parts        []map[string]json.RawMessage `json:"-"`
		FinishReason string                       `json:"-"`
	}
	var (
		candidates = map[int]*candidate{}
		last       map[string]json.RawMessage
		usage      json.RawMessage
		seen       bool
	)
	var chunks [][]byte
	for _, ev := range events {
		ev = bytes.TrimSpace(ev)
		if len(ev) > 0 && ev[0] == '[' {
			var arr []json.RawMessage
			if json.Unmarshal(ev, &arr) == nil {
				for _, a := range arr {
					chunks = append(chunks, a)
				}
			}
			continue
		}
		chunks = append(chunks, ev)
	}
	for _, ch := range chunks {
		ch = geminiUnwrap(ch, "response")
		var r struct {
			Candidates []struct {
				Index   int `json:"index"`
				Content struct {
					Role  string                       `json:"role"`
					Parts []map[string]json.RawMessage `json:"parts"`
				} `json:"content"`
				FinishReason string `json:"finishReason"`
			} `json:"candidates"`
			UsageMetadata json.RawMessage `json:"usageMetadata"`
		}
		if json.Unmarshal(ch, &r) != nil {
			continue
		}
		var top map[string]json.RawMessage
		_ = json.Unmarshal(ch, &top)
		seen = true
		last = top
		if len(r.UsageMetadata) > 0 {
			usage = r.UsageMetadata
		}
		for _, rc := range r.Candidates {
			c := candidates[rc.Index]
			if c == nil {
				c = &candidate{Index: rc.Index}
				candidates[rc.Index] = c
			}
			if rc.Content.Role != "" {
				c.Role = rc.Content.Role
			}
			if rc.FinishReason != "" {
				c.FinishReason = rc.FinishReason
			}
			for _, p := range rc.Content.Parts {
				c.Parts = appendGeminiPart(c.Parts, p)
			}
		}
	}
	if !seen {
		return nil
	}
	indexes := make([]int, 0, len(candidates))
	for i := range candidates {
		indexes = append(indexes, i)
	}
	sort.Ints(indexes)
	var out []map[string]any
	for _, i := range indexes {
		c := candidates[i]
		cand := map[string]any{
			"index":   c.Index,
			"content": map[string]any{"role": firstNonEmptyString(c.Role, "model"), "parts": c.Parts},
		}
		if c.FinishReason != "" {
			cand["finishReason"] = c.FinishReason
		}
		out = append(out, cand)
	}
	if last == nil {
		last = map[string]json.RawMessage{}
	}
	last["candidates"], _ = json.Marshal(out)
	if len(usage) > 0 {
		last["usageMetadata"] = usage
	}
	raw, _ := json.Marshal(last)
	return raw
}

// appendGeminiPart appends p, joining it onto the previous part when both
// are plain text of the same kind (thought or answer).
func appendGeminiPart(parts []map[string]json.RawMessage, p map[string]json.RawMessage) []map[string]json.RawMessage {
	isText := func(m map[string]json.RawMessage) bool {
		_, hasText := m["text"]
		return hasText && len(m) <= 3 // text, thought, thoughtSignature
	}
	if n := len(parts); n > 0 && isText(p) && isText(parts[n-1]) && string(parts[n-1]["thought"]) == string(p["thought"]) {
		prev := parts[n-1]
		joined, _ := json.Marshal(str(prev["text"]) + str(p["text"]))
		prev["text"] = joined
		if sig, ok := p["thoughtSignature"]; ok {
			prev["thoughtSignature"] = sig
		}
		return parts
	}
	return append(parts, p)
}
