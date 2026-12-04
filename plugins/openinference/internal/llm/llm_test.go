package llm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func ptr(tc ToolCall) *ToolCall { return &tc }

func TestParse(t *testing.T) {
	cases := []struct {
		name     string
		format   string
		request  string
		response string
		stream   bool
		want     Call
		// wantOutput are fields the reduced output JSON must contain.
		wantOutput map[string]any
	}{
		{
			name: "anthropic messages stream", format: FormatClaude,
			request: "anthropic_request.json", response: "anthropic_stream.sse", stream: true,
			want: Call{
				System: "anthropic", Operation: "anthropic.messages", RequestModel: "claude-sonnet-4-5",
				InvocationParameters: `{"max_tokens":32000,"metadata":{"user_id":"{\"device_id\":\"d1\",\"session_id\":\"cc-sess\"}"},"model":"claude-sonnet-4-5","stream":true,"temperature":1,"thinking":{"type":"enabled","budget_tokens":10000}}`,
				Input: []Message{
					{Role: "system", Contents: []Part{{Type: "text", Text: "You are Claude Code."}, {Type: "text", Text: "Primary working directory: /Users/me/proj"}}},
					{Role: "user", Contents: []Part{{Type: "text", Text: "What is in this screenshot?"}, {Type: "image", MimeType: "image/png"}}},
					{
						Role: "assistant",
						Contents: []Part{
							{Type: "reasoning", Text: "I should read the file.", Signature: "sig-1"},
							{Type: "text", Text: "Let me look."},
							{Type: "tool_use", ToolCall: ptr(ToolCall{ID: "toolu_01", Name: "Read", Arguments: `{"file_path":"/Users/me/proj/a.go"}`})},
						},
						ToolCalls: []ToolCall{{ID: "toolu_01", Name: "Read", Arguments: `{"file_path":"/Users/me/proj/a.go"}`}},
					},
					{Role: "tool", ToolCallID: "toolu_01", Content: "package a"},
					{Role: "user", Content: "Thanks"},
				},
				Tools: []Tool{{Name: "Read", Description: "Reads a file", Schema: `{"name":"Read","description":"Reads a file","input_schema":{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}}`}},
				Output: []Message{{
					Role: "assistant",
					Contents: []Part{
						{Type: "reasoning", Text: "The file is Go.", Signature: "sig-2"},
						{Type: "text", Text: "It is a Go package."},
						{Type: "tool_use", ToolCall: ptr(ToolCall{ID: "toolu_02", Name: "Bash", Arguments: `{"command":"go test"}`})},
					},
					ToolCalls: []ToolCall{{ID: "toolu_02", Name: "Bash", Arguments: `{"command":"go test"}`}},
				}},
				ResponseModel: "claude-sonnet-4-5-20250929", FinishReason: "tool_use",
				Usage: map[string]int64{"prompt": 2112, "completion": 87, "total": 2199, "prompt_details.cache_read": 2000, "prompt_details.cache_write": 100},
			},
			wantOutput: map[string]any{"id": "msg_01", "stop_reason": "tool_use"},
		},
		{
			name: "anthropic messages non-stream", format: FormatClaude,
			request: "anthropic_request.json", response: "anthropic_response.json",
			wantOutput: map[string]any{"id": "msg_02"},
		},
		{
			name: "openai chat stream", format: FormatOpenAIChat,
			request: "chat_request.json", response: "chat_stream.sse", stream: true,
			want: Call{
				System: "openai", Operation: "openai.chat.completions", RequestModel: "gpt-5",
				InvocationParameters: `{"model":"gpt-5","stream":true,"stream_options":{"include_usage":true},"temperature":0.2}`,
				Input: []Message{
					{Role: "system", Content: "You are helpful."},
					{Role: "user", Contents: []Part{{Type: "text", Text: "Weather in Paris?"}, {Type: "image", URL: "https://example.com/sky.jpg"}, {Type: "image"}}},
					{Role: "assistant", ToolCalls: []ToolCall{{ID: "call_1", Name: "get_weather", Arguments: `{"city":"Paris"}`}}},
					{Role: "tool", ToolCallID: "call_1", Content: "18C sunny"},
				},
				Tools: []Tool{{Name: "get_weather", Description: "Get the weather", Schema: `{"type":"function","function":{"name":"get_weather","description":"Get the weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}`}},
				Output: []Message{{
					Role: "assistant",
					Contents: []Part{
						{Type: "reasoning", Text: "Paris is sunny."},
						{Type: "text", Text: "It is 18C and sunny."},
						{Type: "tool_use", ToolCall: ptr(ToolCall{ID: "call_2", Name: "save", Arguments: `{"note":"sunny"}`})},
					},
					ToolCalls: []ToolCall{{ID: "call_2", Name: "save", Arguments: `{"note":"sunny"}`}},
				}},
				ResponseModel: "gpt-5-2025-08-07", FinishReason: "tool_calls",
				Usage: map[string]int64{"prompt": 120, "completion": 40, "total": 160, "prompt_details.cache_read": 64, "completion_details.reasoning": 16},
			},
			wantOutput: map[string]any{"object": "chat.completion", "id": "chatcmpl-1"},
		},
		{
			name: "openai responses stream", format: FormatOpenAIResponses,
			request: "responses_request.json", response: "responses_stream.sse", stream: true,
			want: Call{
				System: "openai", Operation: "openai.responses", RequestModel: "gpt-5-codex",
				InvocationParameters: `{"include":["reasoning.encrypted_content"],"model":"gpt-5-codex","prompt_cache_key":"cx-sess","reasoning":{"effort":"medium","summary":"auto"},"store":false,"stream":true}`,
				Input: []Message{
					{Role: "system", Content: "You are Codex."},
					{Role: "user", Content: "<environment_context>\n  <cwd>/home/me/proj</cwd>\n</environment_context>"},
					{Role: "user", Content: "List files"},
					{
						Role: "assistant",
						Contents: []Part{
							{Type: "reasoning", ID: "rs_1", Text: "Run ls.", EncryptedContent: "gAAA1"},
							{Type: "tool_use", ToolCall: ptr(ToolCall{ID: "call_a", Name: "shell", Arguments: `{"command":["ls"]}`})},
						},
						ToolCalls: []ToolCall{{ID: "call_a", Name: "shell", Arguments: `{"command":["ls"]}`}},
					},
					{Role: "tool", ToolCallID: "call_a", Content: "a.go\nb.go"},
				},
				Tools: []Tool{
					{Name: "shell", Description: "Runs a command", Schema: `{"type":"function","name":"shell","description":"Runs a command","parameters":{"type":"object"}}`},
					{Name: "web_search", Schema: `{"type":"web_search"}`},
				},
				Output: []Message{{
					Role: "assistant",
					Contents: []Part{
						{Type: "reasoning", ID: "rs_2", Text: "Two files.", EncryptedContent: "gAAA2"},
						{Type: "text", Text: "There are two files."},
					},
				}},
				ResponseModel: "gpt-5-codex", FinishReason: "completed",
				Usage: map[string]int64{"prompt": 900, "completion": 30, "total": 930, "prompt_details.cache_read": 800, "completion_details.reasoning": 12},
			},
			wantOutput: map[string]any{"id": "resp_1", "status": "completed"},
		},
		{
			name: "gemini stream", format: FormatGemini,
			request: "gemini_request.json", response: "gemini_stream.sse", stream: true,
			want: Call{
				System: "google", Operation: "google.generate_content",
				InvocationParameters: `{"generationConfig":{"temperature":0.7,"thinkingConfig":{"includeThoughts":true}}}`,
				Input: []Message{
					{Role: "system", Content: "You are Gemini CLI."},
					{Role: "user", Contents: []Part{{Type: "text", Text: "Weather in Paris?"}, {Type: "image", MimeType: "image/png"}}},
					{Role: "model", ToolCalls: []ToolCall{{Name: "get_weather", Arguments: `{"city":"Paris"}`, ReasoningSignature: "CiQB"}}},
					{Role: "tool", Name: "get_weather", Content: `{"temp":18}`},
				},
				Tools: []Tool{
					{Name: "get_weather", Description: "Get the weather", Schema: `{"name":"get_weather","description":"Get the weather","parameters":{"type":"OBJECT","properties":{"city":{"type":"STRING"}}}}`},
					{Name: "googleSearch", Schema: `{"googleSearch":{}}`},
				},
				Output: []Message{{
					Role: "model",
					Contents: []Part{
						{Type: "reasoning", Text: "Checking the forecast."},
						{Type: "text", Text: "It is 18C in Paris."},
						{Type: "tool_use", ToolCall: ptr(ToolCall{Name: "save", Arguments: `{"note":"sunny"}`, ReasoningSignature: "CiQC"})},
					},
					ToolCalls: []ToolCall{{Name: "save", Arguments: `{"note":"sunny"}`, ReasoningSignature: "CiQC"}},
				}},
				ResponseModel: "gemini-2.5-pro", FinishReason: "STOP",
				Usage: map[string]int64{"prompt": 50, "completion": 30, "total": 80, "prompt_details.cache_read": 32, "completion_details.reasoning": 10},
			},
			wantOutput: map[string]any{"responseId": "r1", "modelVersion": "gemini-2.5-pro"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Parse(tc.format, fixture(t, tc.request), fixture(t, tc.response), tc.stream)
			var out map[string]any
			if err := json.Unmarshal(got.OutputJSON, &out); err != nil {
				t.Fatalf("output JSON: %v: %s", err, got.OutputJSON)
			}
			for k, v := range tc.wantOutput {
				if out[k] != v {
					t.Errorf("output[%s] = %v, want %v", k, out[k], v)
				}
			}
			if tc.want.System == "" {
				return
			}
			got.OutputJSON = nil
			compare(t, got, tc.want)
		})
	}
}

func compare(t *testing.T, got, want Call) {
	t.Helper()
	check := func(field string, g, w any) {
		if !reflect.DeepEqual(g, w) {
			gj, _ := json.MarshalIndent(g, "", " ")
			wj, _ := json.MarshalIndent(w, "", " ")
			t.Errorf("%s:\ngot  %s\nwant %s", field, gj, wj)
		}
	}
	check("System", got.System, want.System)
	check("Operation", got.Operation, want.Operation)
	check("RequestModel", got.RequestModel, want.RequestModel)
	check("InvocationParameters", got.InvocationParameters, want.InvocationParameters)
	check("Input", got.Input, want.Input)
	check("Tools", got.Tools, want.Tools)
	check("Output", got.Output, want.Output)
	check("ResponseModel", got.ResponseModel, want.ResponseModel)
	check("FinishReason", got.FinishReason, want.FinishReason)
	check("Usage", got.Usage, want.Usage)
}

func TestParseNonStreamResponses(t *testing.T) {
	cases := []struct {
		name, format, response string
		wantOut                []Message
		wantUsage              map[string]int64
	}{
		{
			name: "anthropic", format: FormatClaude,
			response:  `{"id":"m","role":"assistant","model":"claude-x","content":[{"type":"redacted_thinking","data":"EmwK"},{"type":"text","text":"Hi"}],"stop_reason":"end_turn","usage":{"input_tokens":20,"output_tokens":5}}`,
			wantOut:   []Message{{Role: "assistant", Contents: []Part{{Type: "reasoning", Data: "EmwK"}, {Type: "text", Text: "Hi"}}}},
			wantUsage: map[string]int64{"prompt": 20, "completion": 5, "total": 25},
		},
		{
			name: "openai chat", format: FormatOpenAIChat,
			response:  `{"id":"c","model":"gpt-x","choices":[{"index":0,"message":{"role":"assistant","content":"Hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`,
			wantOut:   []Message{{Role: "assistant", Content: "Hello"}},
			wantUsage: map[string]int64{"prompt": 3, "completion": 1, "total": 4},
		},
		{
			name: "openai responses", format: FormatOpenAIResponses,
			response:  `{"id":"r","model":"gpt-x","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"function_call","call_id":"c1","name":"f","arguments":"{}"}],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}`,
			wantOut:   []Message{{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Name: "f", Arguments: "{}"}}}},
			wantUsage: map[string]int64{"prompt": 5, "completion": 2, "total": 7},
		},
		{
			name: "gemini cli envelope", format: FormatGemini,
			response:  `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":1,"totalTokenCount":5}}}`,
			wantOut:   []Message{{Role: "model", Content: "Hi"}},
			wantUsage: map[string]int64{"prompt": 4, "completion": 1, "total": 5},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Parse(tc.format, nil, []byte(tc.response), false)
			if !reflect.DeepEqual(got.Output, tc.wantOut) {
				t.Errorf("output = %+v, want %+v", got.Output, tc.wantOut)
			}
			if !reflect.DeepEqual(got.Usage, tc.wantUsage) {
				t.Errorf("usage = %v, want %v", got.Usage, tc.wantUsage)
			}
			if string(got.OutputJSON) != tc.response {
				t.Errorf("non-stream output must be the body verbatim")
			}
		})
	}
}

// A Responses stream cut short has no response.completed; the finished
// items, or else the text deltas, still give the answer.
func TestResponsesStreamCutShort(t *testing.T) {
	full := string(fixture(t, "responses_stream.sse"))
	cut := full[:len(full)-len(full[indexOf(full, "event: response.completed"):])]
	got := Parse(FormatOpenAIResponses, nil, []byte(cut), true)
	want := []Message{{Role: "assistant", Contents: []Part{
		{Type: "reasoning", ID: "rs_2", Text: "Two files.", EncryptedContent: "gAAA2"},
		{Type: "text", Text: "There are two files."},
	}}}
	if !reflect.DeepEqual(got.Output, want) || got.ResponseModel != "gpt-5-codex" || got.FinishReason != "incomplete" {
		t.Errorf("got %+v", got)
	}

	deltasOnly := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"par\"}\n\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"tial\"}\n\n"
	got = Parse(FormatOpenAIResponses, nil, []byte(deltasOnly), true)
	if !reflect.DeepEqual(got.Output, []Message{{Role: "assistant", Content: "partial"}}) {
		t.Errorf("deltas = %+v", got.Output)
	}
}

func TestParseTolerates(t *testing.T) {
	// Failed requests have no response; unknown protocols are named only.
	c := Parse(FormatClaude, []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`), nil, true)
	if len(c.Input) != 1 || c.Output != nil || c.OutputJSON != nil {
		t.Errorf("no response: %+v", c)
	}
	c = Parse(FormatOpenAIChat, []byte(`not json`), []byte(`data: {broken`), true)
	if c.System != "openai" || c.Input != nil || c.OutputJSON != nil {
		t.Errorf("malformed: %+v", c)
	}
	c = Parse("interactions", []byte(`{}`), []byte(`{}`), false)
	if c.System != "interactions" || c.OutputJSON != nil {
		t.Errorf("unknown protocol: %+v", c)
	}
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
