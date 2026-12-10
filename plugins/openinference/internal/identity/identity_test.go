package identity

import (
	"net/http"
	"strings"
	"testing"

	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/config"
)

func TestIdentify(t *testing.T) {
	laptop := config.CallerScope("sk-laptop")
	names := map[string]string{laptop: "laptop"}
	claudeUA := http.Header{"User-Agent": {"claude-cli/2.1.0 (external, cli)"}}
	fp := func(body string) string { return conversationFingerprint([]byte(body)) }
	cases := []struct {
		name    string
		headers http.Header
		body    string
		scope   string
		want    Identity
	}{
		{
			name:    "named key and known tool",
			headers: http.Header{"User-Agent": {"claude-cli/2.1.0 (external, cli)"}, "X-Claude-Code-Session-Id": {"cc-1"}, "X-Claude-Code-Agent-Id": {"agent-7"}},
			scope:   laptop,
			want:    Identity{User: "laptop", Harness: "claude", HarnessVersion: "2.1.0", SessionID: "cc-1", AgentID: "agent-7"},
		},
		{
			name:    "codex session header and cwd",
			headers: http.Header{"User-Agent": {"codex_cli_rs/0.50.0 (Mac OS 15.0; arm64)"}, "session_id": {"cx-1"}},
			body:    `{"input":[{"role":"user","content":[{"type":"input_text","text":"<environment_context>\n  <cwd>/home/me/proj</cwd>\n</environment_context>"}]}]}`,
			scope:   config.CallerScope("sk-other"),
			want:    Identity{Harness: "codex", HarnessVersion: "0.50.0", SessionID: "cx-1", Cwd: "/home/me/proj"},
		},
		{
			name:  "unknown tool falls back to a fingerprint",
			body:  `{"messages":[{"role":"user","content":"hi"}]}`,
			scope: laptop,
			want:  Identity{User: "laptop", Harness: UnknownHarness, SessionID: fp(`{"messages":[{"role":"user","content":"hi"}]}`)},
		},
		{
			name:    "generic session header",
			headers: http.Header{"X-Session-Id": {"s-9"}},
			want:    Identity{Harness: UnknownHarness, SessionID: "s-9"},
		},
		{
			name:    "claude session from metadata json",
			headers: claudeUA,
			body:    `{"metadata":{"user_id":"{\"device_id\":\"d\",\"session_id\":\"cc-2\"}"}}`,
			want:    Identity{Harness: "claude", HarnessVersion: "2.1.0", SessionID: "cc-2"},
		},
		{
			name:    "claude session from legacy metadata",
			headers: claudeUA,
			body:    `{"metadata":{"user_id":"user_ab12_account__session_01a06a06-e830-7da9-a866-98470a94389c"}}`,
			want:    Identity{Harness: "claude", HarnessVersion: "2.1.0", SessionID: "01a06a06-e830-7da9-a866-98470a94389c"},
		},
		{
			name:    "codex embedded in another app",
			headers: http.Header{"User-Agent": {"t3code/0.174.0 (Mac OS 26.3.0; arm64) unknown (t3code; 1.0)"}, "X-Codex-Window-Id": {"cx-3:0"}, "Session-Id": {"cx-3"}},
			want:    Identity{Harness: "codex", HarnessVersion: "0.174.0", SessionID: "cx-3"},
		},
		{
			name:    "unknown tool has no version",
			headers: http.Header{"User-Agent": {"python-requests/2.32.0"}, "X-Session-Id": {"s-1"}},
			want:    Identity{Harness: UnknownHarness, SessionID: "s-1"},
		},
		{
			name:    "codex prompt cache key",
			headers: http.Header{"User-Agent": {"codex_cli_rs/0.50.0"}},
			body:    `{"prompt_cache_key":"pck-1","input":[]}`,
			want:    Identity{Harness: "codex", HarnessVersion: "0.50.0", SessionID: "pck-1"},
		},
		{
			name:    "opencode working directory",
			headers: http.Header{"User-Agent": {"opencode/0.15.2"}},
			body:    `{"messages":[{"role":"system","content":"<env>\n  Working directory: /work/site\n</env>"}]}`,
			want:    Identity{Harness: "opencode", HarnessVersion: "0.15.2", Cwd: "/work/site", SessionID: fp(`{"messages":[{"role":"system","content":"<env>\n  Working directory: /work/site\n</env>"}]}`)},
		},
		{
			name:    "gemini cli",
			headers: http.Header{"User-Agent": {"GeminiCLI/0.9.0 (linux; x64)"}},
			body:    `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			want:    Identity{Harness: "gemini", HarnessVersion: "0.9.0", SessionID: fp(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)},
		},
		{
			name:    "windows working directory",
			headers: claudeUA,
			body:    `{"system":"Primary working directory: C:\\Users\\me\\proj\nPlatform: win32"}`,
			want:    Identity{Harness: "claude", HarnessVersion: "2.1.0", Cwd: `C:\Users\me\proj`, SessionID: fp(`{"system":"Primary working directory: C:\\Users\\me\\proj\nPlatform: win32"}`)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Identify(tc.headers, []byte(tc.body), tc.scope, names); got != tc.want {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestConversationFingerprint(t *testing.T) {
	first := `{"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hi"}]}`
	later := `{"system":[{"type":"text","text":"sys"}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"yo"},{"role":"user","content":"more"}]}`
	other := `{"system":[{"type":"text","text":"sys"}],"messages":[{"role":"user","content":"different"}]}`

	a, b, c := conversationFingerprint([]byte(first)), conversationFingerprint([]byte(later)), conversationFingerprint([]byte(other))
	if !strings.HasPrefix(a, "cpa-") || len(a) != 20 {
		t.Errorf("fingerprint format %q", a)
	}
	if a != b {
		t.Errorf("same conversation fingerprinted differently: %s vs %s", a, b)
	}
	if a == c {
		t.Error("different conversations share a fingerprint")
	}
}

func TestProjectDir(t *testing.T) {
	cases := map[string]string{
		// The conversation quotes the phrase before the real environment block.
		`{"messages":[{"role":"user","content":"it matched ` + "`Primary working directory: ...`" + `"},{"role":"user","content":"<env>\nPrimary working directory: /Users/me/proj\n</env>"}]}`: "/Users/me/proj",
		// The system prompt wins over a path quoted in the conversation.
		`{"messages":[{"role":"user","content":"Primary working directory: /tmp/quoted"}],"system":"Primary working directory: /srv/real\n"}`: "/srv/real",
		`{"instructions":"Working directory: ~/code/app\n"}`:                               "~/code/app",
		`{"messages":[{"role":"user","content":"Primary working directory: not a path"}]}`: "",
	}
	for body, want := range cases {
		if got := projectDir([]byte(body)); got != want {
			t.Errorf("projectDir(%s) = %q, want %q", body, got, want)
		}
	}
}
