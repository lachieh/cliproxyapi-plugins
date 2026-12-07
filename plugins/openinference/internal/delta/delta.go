// Package delta keeps a span from repeating what earlier spans of the same
// session already recorded.
//
// Coding agents resend the whole conversation on every model call. The
// Tracker remembers, per session, hashes of the input messages, system
// prompt and tools of recent spans, and reduces each new call to the input
// messages after the longest matching prefix, plus the system prompt and
// tools when they changed. Each reduced span names the span it extends, so a
// reader can rebuild any call's full input by following those links.
//
// Only hashes are kept, never message bodies.
package delta

import (
	"container/list"
	"encoding/json"
	"hash/fnv"
	"sync"
	"time"

	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/llm"
)

// Delta is the input one span records.
type Delta struct {
	// BaseSpanID is the hex span ID whose input this span extends. Empty
	// when the span records its full input.
	BaseSpanID string
	// Offset is the index, in the call's full input messages, of the first
	// recorded non-system message. Total is the full input's length.
	Offset, Total int
	// SystemOmitted and ToolsOmitted are set when the system prompt or the
	// tool list equals the base span's and is left out.
	SystemOmitted, ToolsOmitted bool
	// Input and Tools are what the span records. Input starts with the
	// system messages unless SystemOmitted.
	Input []llm.Message
	Tools []llm.Tool
}

// Full is the delta of a call recorded whole.
func Full(c llm.Call) Delta {
	return Delta{Total: len(c.Input), Input: c.Input, Tools: c.Tools}
}

// Defaults for NewTracker.
const (
	DefaultMaxSessions = 2048
	DefaultMaxBranches = 4
	DefaultIdleTTL     = 6 * time.Hour
)

// Tracker holds per-session state for the most recently used sessions.
// It is safe for concurrent use.
type Tracker struct {
	maxSessions, maxBranches int
	ttl                      time.Duration
	now                      func() time.Time

	mu       sync.Mutex
	lru      *list.List // of *session, most recently used first
	sessions map[string]*list.Element
}

// session is one key's recent branches. A session can have several live
// conversations at once, such as Claude Code's side queries for titles and
// summaries, so each is kept as its own branch rather than overwriting the
// main one.
type session struct {
	key      string
	used     time.Time
	branches []*branch // most recently used first
}

type branch struct {
	spanID   string
	system   uint64
	tools    uint64
	messages []uint64
}

// NewTracker keeps at most maxSessions sessions of at most maxBranches
// branches each, and forgets a session idle for ttl.
func NewTracker(maxSessions, maxBranches int, ttl time.Duration) *Tracker {
	return &Tracker{
		maxSessions: max(maxSessions, 1),
		maxBranches: max(maxBranches, 1),
		ttl:         ttl,
		now:         time.Now,
		lru:         list.New(),
		sessions:    map[string]*list.Element{},
	}
}

// Diff reduces call c of session key to what is new since the closest
// earlier span of that session. Commit must be called with the new span's
// ID once it exists, so later calls can extend it; until then concurrent
// calls diff against older spans and record a little more.
//
// An empty key, or a call with no input, is recorded whole and leaves no
// state.
func (t *Tracker) Diff(key string, c llm.Call) (Delta, func(spanID string)) {
	full := Full(c)
	if key == "" || len(c.Input) == 0 {
		return full, func(string) {}
	}
	nsys := systemCount(c.Input)
	cur := branch{
		system:   hashOf(c.Input[:nsys]),
		tools:    hashOf(c.Tools),
		messages: make([]uint64, 0, len(c.Input)-nsys),
	}
	for _, m := range c.Input[nsys:] {
		cur.messages = append(cur.messages, hashOf(m))
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	t.expire(now)

	var base *branch
	matched := 0
	if el, ok := t.sessions[key]; ok {
		for _, b := range el.Value.(*session).branches {
			if n := commonPrefix(b.messages, cur.messages); n > matched {
				base, matched = b, n
			}
		}
	}
	d := full
	if base != nil {
		d.BaseSpanID = base.spanID
		d.Offset = nsys + matched
		d.SystemOmitted = nsys > 0 && base.system == cur.system
		d.ToolsOmitted = len(c.Tools) > 0 && base.tools == cur.tools
		d.Input = nil
		if !d.SystemOmitted {
			d.Input = append(d.Input, c.Input[:nsys]...)
		}
		d.Input = append(d.Input, c.Input[d.Offset:]...)
		if d.ToolsOmitted {
			d.Tools = nil
		}
	}

	return d, func(spanID string) {
		if spanID == "" {
			return
		}
		cur.spanID = spanID
		t.mu.Lock()
		defer t.mu.Unlock()
		t.store(key, base, &cur, t.now())
	}
}

// store makes next the most recent branch of key, in place of replaced
// when that branch is still held.
func (t *Tracker) store(key string, replaced, next *branch, now time.Time) {
	var s *session
	if el, ok := t.sessions[key]; ok {
		s = el.Value.(*session)
		t.lru.MoveToFront(el)
	} else {
		s = &session{key: key}
		t.sessions[key] = t.lru.PushFront(s)
		for t.lru.Len() > t.maxSessions {
			t.remove(t.lru.Back())
		}
	}
	s.used = now
	kept := []*branch{next}
	for _, b := range s.branches {
		if b != replaced && len(kept) < t.maxBranches {
			kept = append(kept, b)
		}
	}
	s.branches = kept
}

// expire forgets sessions idle longer than the TTL.
func (t *Tracker) expire(now time.Time) {
	if t.ttl <= 0 {
		return
	}
	for el := t.lru.Back(); el != nil && now.Sub(el.Value.(*session).used) > t.ttl; el = t.lru.Back() {
		t.remove(el)
	}
}

func (t *Tracker) remove(el *list.Element) {
	t.lru.Remove(el)
	delete(t.sessions, el.Value.(*session).key)
}

// Len reports how many sessions are held.
func (t *Tracker) Len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lru.Len()
}

// systemCount is the length of the leading run of system messages: the
// system prompt, however the protocol carries it.
func systemCount(input []llm.Message) int {
	n := 0
	for n < len(input) && input[n].Role == "system" {
		n++
	}
	return n
}

func commonPrefix(a, b []uint64) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// hashOf hashes v's JSON encoding. Every recorded field of a message is
// exported, so equal hashes mean equal recorded content.
func hashOf(v any) uint64 {
	h := fnv.New64a()
	_ = json.NewEncoder(h).Encode(v)
	return h.Sum64()
}
