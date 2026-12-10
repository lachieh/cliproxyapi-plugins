// Package identity works out who sent a proxied request, and in which
// session and project, from what coding agents already send.
package identity

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
)

// UnknownHarness is the harness for clients that aren't recognized.
const UnknownHarness = "cliproxyapi"

// Identity is what is known about who sent a request.
type Identity struct {
	// User is the name of the client API key the request used, if it is named.
	User           string
	Harness        string
	HarnessVersion string
	SessionID      string
	// Cwd is the project directory the coding agent is working in.
	Cwd string
	// AgentID marks a Claude Code subagent's turns within the session.
	AgentID string
}

// harnesses identifies coding agents by User-Agent.
var harnesses = []struct {
	marker, id string
}{
	{"claude-cli", "claude"},
	{"claude-code", "claude"},
	{"codex", "codex"},
	{"opencode", "opencode"},
	{"gemini-cli", "gemini"},
	{"geminicli", "gemini"},
}

// jsonPath captures an absolute path inside a JSON string.
const jsonPath = `((?:/|~/|[A-Za-z]:\\\\)(?:[^"\\<]|\\\\)*)`

var (
	userAgentVersion   = regexp.MustCompile(`^[^/\s]+[/\s]v?(\d[\w.+-]*)`)
	claudeLegacyUserID = regexp.MustCompile(`_session_([0-9a-fA-F-]{36})`)
	// Coding agents state the working directory in their prompts: Claude Code
	// and OpenCode in the system prompt, Codex in an <environment_context>
	// message. These match JSON-encoded text, so a path starts with /, ~/ or a
	// drive letter and ends at an escaped newline, a quote or a tag.
	cwdPatterns = []*regexp.Regexp{
		regexp.MustCompile(`Primary working directory: ` + jsonPath),
		regexp.MustCompile(`<cwd>` + jsonPath + `</cwd>`),
		regexp.MustCompile(`Working directory: ` + jsonPath),
	}
)

// Identify reads the request's identity. keyNames maps client API key caller
// scopes to names (see config.CallerScope).
func Identify(headers http.Header, request []byte, callerScope string, keyNames map[string]string) Identity {
	id := Identity{
		User:      keyNames[callerScope],
		AgentID:   header(headers, "X-Claude-Code-Agent-Id"),
		SessionID: sessionID(headers, request),
		Cwd:       projectDir(request),
		Harness:   UnknownHarness,
	}
	ua := strings.ToLower(header(headers, "User-Agent"))
	for _, h := range harnesses {
		if strings.Contains(ua, h.marker) {
			id.Harness = h.id
			break
		}
	}
	if id.Harness == UnknownHarness && sentByCodex(headers) {
		id.Harness = "codex"
	}
	if id.Harness != UnknownHarness {
		if m := userAgentVersion.FindStringSubmatch(ua); m != nil {
			id.HarnessVersion = m[1]
		}
	}
	return id
}

// sentByCodex reports whether a request carries Codex's own headers. Codex
// starts its User-Agent with the client's name, so a Codex embedded in another
// app (an app-server client such as T3 Code) has no "codex" in it; the version
// after that name is still Codex's.
func sentByCodex(headers http.Header) bool {
	for k := range headers {
		if strings.HasPrefix(strings.ToLower(k), "x-codex-") {
			return true
		}
	}
	return false
}

// sessionID returns the session ID a coding agent sent, or else a
// fingerprint of the conversation.
func sessionID(headers http.Header, request []byte) string {
	if v := firstNonEmpty(
		header(headers, "X-Claude-Code-Session-Id"),
		header(headers, "Session_id"),
		header(headers, "Session-Id"),
		header(headers, "X-Session-Id"),
	); v != "" {
		return v
	}
	var body struct {
		Metadata struct {
			UserID string `json:"user_id"`
		} `json:"metadata"`
		// Codex sets prompt_cache_key to its conversation ID.
		PromptCacheKey string `json:"prompt_cache_key"`
	}
	_ = json.Unmarshal(request, &body)
	return firstNonEmpty(claudeSessionFromUserID(body.Metadata.UserID), body.PromptCacheKey, conversationFingerprint(request))
}

// claudeSessionFromUserID reads the session from Claude Code's
// metadata.user_id, which is either a JSON object or the legacy
// "user_<hash>_account_<uuid>_session_<uuid>" string.
func claudeSessionFromUserID(userID string) string {
	if strings.HasPrefix(userID, "{") {
		var v struct {
			SessionID string `json:"session_id"`
		}
		if json.Unmarshal([]byte(userID), &v) == nil {
			return v.SessionID
		}
		return ""
	}
	if m := claudeLegacyUserID.FindStringSubmatch(userID); m != nil {
		return m[1]
	}
	return ""
}

// projectDir reads the working directory from the system prompt, or failing
// that from anywhere in the request. The system prompt goes first because the
// conversation can quote these phrases.
func projectDir(request []byte) string {
	var body struct {
		System            json.RawMessage `json:"system"`
		Instructions      json.RawMessage `json:"instructions"`
		SystemInstruction json.RawMessage `json:"systemInstruction"`
	}
	_ = json.Unmarshal(request, &body)
	for _, text := range [][]byte{body.System, body.Instructions, body.SystemInstruction, request} {
		for _, re := range cwdPatterns {
			if m := re.FindSubmatch(text); m != nil {
				return strings.TrimSpace(strings.ReplaceAll(string(m[1]), `\\`, `\`))
			}
		}
	}
	return ""
}

// conversationFingerprint hashes the system prompt and first message of a
// Chat Completions, Messages, Responses or Gemini request. Cache-control
// markers are removed because clients move them between turns.
func conversationFingerprint(request []byte) string {
	var body struct {
		System            json.RawMessage   `json:"system"`
		Instructions      json.RawMessage   `json:"instructions"`
		SystemInstruction json.RawMessage   `json:"systemInstruction"`
		Messages          []json.RawMessage `json:"messages"`
		Contents          []json.RawMessage `json:"contents"`
		Input             json.RawMessage   `json:"input"`
	}
	if json.Unmarshal(request, &body) != nil {
		return ""
	}
	opening := []any{canonical(body.System), canonical(body.Instructions)}
	if len(body.SystemInstruction) > 0 {
		opening = append(opening, canonical(body.SystemInstruction))
	}
	if len(body.Messages) > 0 {
		opening = append(opening, canonical(body.Messages[0]))
	}
	if len(body.Contents) > 0 {
		opening = append(opening, canonical(body.Contents[0]))
	}
	var input []json.RawMessage
	if json.Unmarshal(body.Input, &input) == nil && len(input) > 0 {
		opening = append(opening, canonical(input[0]))
	} else {
		opening = append(opening, canonical(body.Input))
	}
	// encoding/json sorts map keys, so equal content always hashes equally.
	raw, _ := json.Marshal(opening)
	sum := sha256.Sum256(raw)
	return "cpa-" + hex.EncodeToString(sum[:8])
}

func canonical(raw json.RawMessage) any {
	var v any
	if len(raw) == 0 || json.Unmarshal(raw, &v) != nil {
		return nil
	}
	return stripCacheControl(v)
}

func stripCacheControl(v any) any {
	switch t := v.(type) {
	case map[string]any:
		delete(t, "cache_control")
		for k, child := range t {
			t[k] = stripCacheControl(child)
		}
	case []any:
		for i, child := range t {
			t[i] = stripCacheControl(child)
		}
	}
	return v
}

// header looks a header up case-insensitively, because the host forwards
// client headers without guaranteeing canonical keys.
func header(h http.Header, name string) string {
	if v := strings.TrimSpace(h.Get(name)); v != "" {
		return v
	}
	for k, vs := range h {
		if strings.EqualFold(k, name) && len(vs) > 0 {
			return strings.TrimSpace(vs[0])
		}
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
