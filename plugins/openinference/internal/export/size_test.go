package export

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/capture"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/delta"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/identity"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/llm"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/span"
)

// claudeSession returns the requests and responses of a Claude Code session
// of the given number of calls: a 20 KiB system prompt, 40 tools of 1 KiB,
// and on each call one tool call of the model and its 4 KiB result.
func claudeSession(calls int) []capture.Exchange {
	system := strings.Repeat("You are Claude Code. ", 1000)
	var tools []map[string]any
	for i := range 40 {
		tools = append(tools, map[string]any{
			"name": fmt.Sprintf("Tool%d", i), "description": strings.Repeat("Does a thing. ", 40),
			"input_schema": map[string]any{"type": "object"},
		})
	}
	messages := []map[string]any{{"role": "user", "content": "Fix the failing test."}}
	headers := http.Header{"X-Claude-Code-Session-Id": {"session-1"}, "User-Agent": {"claude-cli/2.1.0"}}
	var out []capture.Exchange
	for i := range calls {
		req, _ := json.Marshal(map[string]any{
			"model": "claude-x", "max_tokens": 32000, "stream": false,
			"system":   []map[string]any{{"type": "text", "text": system, "cache_control": map[string]string{"type": "ephemeral"}}},
			"messages": messages, "tools": tools,
		})
		use := map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%d", i), "name": "Tool1", "input": map[string]string{"path": fmt.Sprintf("/src/file%d.go", i)}}
		reply := []map[string]any{{"type": "text", "text": "Let me read that file."}, use}
		resp, _ := json.Marshal(map[string]any{
			"id": fmt.Sprintf("msg_%d", i), "type": "message", "role": "assistant", "model": "claude-x",
			"content": reply, "stop_reason": "tool_use",
			"usage": map[string]int{"input_tokens": 10, "output_tokens": 20},
		})
		out = append(out, capture.Exchange{
			SourceFormat: llm.FormatClaude, UpstreamFormat: "claude", Model: "claude-x",
			RequestHeaders: headers, Request: req, Response: resp, Outcome: capture.OutcomeSucceeded,
		})
		messages = append(messages,
			map[string]any{"role": "assistant", "content": reply},
			map[string]any{"role": "user", "content": []map[string]any{{
				"type": "tool_result", "tool_use_id": use["id"], "content": strings.Repeat(fmt.Sprintf("line %d of the file\n", i), 200),
			}}},
		)
	}
	return out
}

// spanBytes is the size of a span's attribute keys and values.
func spanBytes(s span.Span) int {
	n := 0
	for _, kv := range s.Attributes {
		n += len(kv.Key) + len(kv.Value.Emit())
	}
	return n
}

// A 200-call session's spans grow with the conversation when each records
// its whole input, and stay the size of one turn when each records its delta.
func TestSessionSpanSize(t *testing.T) {
	const calls = 200
	tracker := delta.NewTracker(delta.DefaultMaxSessions, delta.DefaultMaxBranches, delta.DefaultIdleTTL)
	var fullTotal, deltaTotal, fullLast, deltaLast int
	for i, x := range claudeSession(calls) {
		c := llm.Parse(x.SourceFormat, x.Request, x.Response, x.Stream)
		id := identity.Identify(x.RequestHeaders, x.Request, x.CallerScope, nil)
		d, commit := tracker.Diff(sessionKey(x, id), c)
		full := spanBytes(span.Build(x, c, id, delta.Full(c)))
		reduced := spanBytes(span.Build(x, c, id, d))
		commit(fmt.Sprintf("%016x", i+1))
		fullTotal += full
		deltaTotal += reduced
		fullLast, deltaLast = full, reduced
	}
	t.Logf("%d calls: full spans %.1f MiB (last %.0f KiB), delta spans %.1f MiB (last %.1f KiB)",
		calls, mib(fullTotal), kib(fullLast), mib(deltaTotal), kib(deltaLast))
	// The last call adds one reply and one 4 KiB tool result.
	if deltaLast > 16<<10 {
		t.Errorf("last delta span is %.1f KiB, want the size of one turn", kib(deltaLast))
	}
	if deltaTotal*20 > fullTotal {
		t.Errorf("delta spans total %d bytes, full spans %d: want under 5%%", deltaTotal, fullTotal)
	}
}

func mib(n int) float64 { return float64(n) / (1 << 20) }
func kib(n int) float64 { return float64(n) / (1 << 10) }
