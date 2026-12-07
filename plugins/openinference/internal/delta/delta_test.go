package delta

import (
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/llm"
)

func msg(role, text string) llm.Message { return llm.Message{Role: role, Content: text} }

var (
	system = msg("system", "You are a coding agent.")
	tools  = []llm.Tool{{Name: "Read", Schema: `{"name":"Read"}`}}
)

// conversation returns a call whose input is the system prompt and turns
// user/assistant messages.
func conversation(turns int) llm.Call {
	c := llm.Call{Input: []llm.Message{system}, Tools: tools}
	for i := range turns {
		c.Input = append(c.Input, msg("user", fmt.Sprintf("q%d", i)), msg("assistant", fmt.Sprintf("a%d", i)))
	}
	return c
}

// rebuild returns a span's full input from the spans recorded so far,
// following base span IDs, as a reader of the exported spans would.
func rebuild(t *testing.T, spans map[string]Delta, id string) []llm.Message {
	t.Helper()
	d, ok := spans[id]
	if !ok {
		t.Fatalf("base span %s was never recorded", id)
	}
	if d.BaseSpanID == "" {
		return d.Input
	}
	base := rebuild(t, spans, d.BaseSpanID)
	baseSys := systemCount(base)
	recorded := d.Input
	sys := base[:baseSys]
	if !d.SystemOmitted {
		n := systemCount(recorded)
		sys, recorded = recorded[:n], recorded[n:]
	}
	full := append([]llm.Message{}, sys...)
	full = append(full, base[baseSys:baseSys+d.Offset-len(sys)]...)
	return append(full, recorded...)
}

// recorder diffs calls through a tracker and keeps every span's delta.
type recorder struct {
	t     *testing.T
	tr    *Tracker
	spans map[string]Delta
	n     int
}

func newRecorder(t *testing.T, tr *Tracker) *recorder {
	return &recorder{t: t, tr: tr, spans: map[string]Delta{}}
}

func (r *recorder) record(key string, c llm.Call) (string, Delta) {
	r.t.Helper()
	d, commit := r.tr.Diff(key, c)
	r.n++
	id := fmt.Sprintf("span-%d", r.n)
	r.spans[id] = d
	commit(id)
	if got := rebuild(r.t, r.spans, id); !reflect.DeepEqual(got, c.Input) {
		r.t.Fatalf("%s rebuilds to %d messages %v, want %d %v", id, len(got), got, len(c.Input), c.Input)
	}
	return id, d
}

func newTracker() *Tracker { return NewTracker(DefaultMaxSessions, DefaultMaxBranches, DefaultIdleTTL) }

// Each call of a session records only the messages added since the last.
func TestSessionRecordsOnlyNewMessages(t *testing.T) {
	r := newRecorder(t, newTracker())
	first, d := r.record("s", conversation(1))
	if d.BaseSpanID != "" || len(d.Input) != 3 || len(d.Tools) != 1 {
		t.Fatalf("first call: %+v, want the whole input", d)
	}
	prev := first
	for turns := 2; turns <= 50; turns++ {
		id, d := r.record("s", conversation(turns))
		want := []llm.Message{msg("user", fmt.Sprintf("q%d", turns-1)), msg("assistant", fmt.Sprintf("a%d", turns-1))}
		if d.BaseSpanID != prev || !reflect.DeepEqual(d.Input, want) {
			t.Fatalf("turn %d: base %s input %v, want base %s input %v", turns, d.BaseSpanID, d.Input, prev, want)
		}
		if d.Offset != 1+2*(turns-1) || d.Total != 1+2*turns || !d.SystemOmitted || !d.ToolsOmitted || d.Tools != nil {
			t.Fatalf("turn %d: %+v", turns, d)
		}
		prev = id
	}
}

// The system prompt and tools are recorded on the first call and again only
// when they change.
func TestSystemAndToolsRecordedWhenChanged(t *testing.T) {
	r := newRecorder(t, newTracker())
	r.record("s", conversation(1))

	c := conversation(2)
	c.Input[0] = msg("system", "You are a different agent.")
	_, d := r.record("s", c)
	if d.SystemOmitted || !reflect.DeepEqual(d.Input[0], c.Input[0]) || !d.ToolsOmitted {
		t.Fatalf("changed system prompt: %+v", d)
	}
	if d.Offset != 3 || len(d.Input) != 3 {
		t.Fatalf("changed system prompt resent the conversation: %+v", d)
	}

	c = conversation(3)
	c.Input[0] = msg("system", "You are a different agent.")
	c.Tools = append(c.Tools, llm.Tool{Name: "Write"})
	_, d = r.record("s", c)
	if !d.SystemOmitted || d.ToolsOmitted || len(d.Tools) != 2 {
		t.Fatalf("changed tools: %+v", d)
	}

	c = conversation(4)
	c.Input[0] = msg("system", "You are a different agent.")
	c.Tools = append(c.Tools, llm.Tool{Name: "Write"})
	_, d = r.record("s", c)
	if !d.SystemOmitted || !d.ToolsOmitted || d.Tools != nil {
		t.Fatalf("unchanged again: %+v", d)
	}
}

// An edited or compacted history records from the first differing message;
// one with nothing in common records everything.
func TestPrefixMismatch(t *testing.T) {
	r := newRecorder(t, newTracker())
	r.record("s", conversation(5))

	edited := conversation(6)
	edited.Input[5] = msg("user", "edited")
	_, d := r.record("s", edited)
	if d.Offset != 5 || len(d.Input) != 8 {
		t.Fatalf("edited history: offset %d, %d recorded, want 5 and 8", d.Offset, len(d.Input))
	}

	compacted := llm.Call{Input: []llm.Message{system, msg("user", "summary of everything")}, Tools: tools}
	_, d = r.record("s", compacted)
	if d.BaseSpanID != "" || len(d.Input) != 2 || len(d.Tools) != 1 {
		t.Fatalf("compacted history: %+v, want the whole input", d)
	}
}

// Calls with no session, or no input, are recorded whole and leave no state.
func TestNoSession(t *testing.T) {
	tr := newTracker()
	for range 3 {
		d, commit := tr.Diff("", conversation(3))
		commit("span")
		if d.BaseSpanID != "" || len(d.Input) != 7 || len(d.Tools) != 1 {
			t.Fatalf("no session: %+v", d)
		}
	}
	_, commit := tr.Diff("s", llm.Call{})
	commit("span")
	if tr.Len() != 0 {
		t.Errorf("%d sessions held, want 0", tr.Len())
	}
}

// The least recently used session is forgotten beyond the limit, and an idle
// one after the TTL.
func TestEviction(t *testing.T) {
	tr := NewTracker(2, 1, time.Hour)
	now := time.Unix(0, 0)
	tr.now = func() time.Time { return now }
	r := newRecorder(t, tr)
	r.record("a", conversation(1))
	r.record("b", conversation(1))
	r.record("a", conversation(2)) // a is now the most recent
	r.record("c", conversation(1)) // evicts b
	if tr.Len() != 2 {
		t.Fatalf("%d sessions, want 2", tr.Len())
	}
	if _, d := r.record("b", conversation(2)); d.BaseSpanID != "" {
		t.Errorf("evicted session b diffed against %s", d.BaseSpanID)
	}
	if _, d := r.record("b", conversation(3)); d.BaseSpanID == "" {
		t.Error("session b was not tracked again")
	}

	now = now.Add(2 * time.Hour)
	if _, d := r.record("b", conversation(4)); d.BaseSpanID != "" {
		t.Errorf("idle session diffed against %s", d.BaseSpanID)
	}
	if tr.Len() != 1 {
		t.Errorf("%d sessions after the TTL, want 1", tr.Len())
	}
}

// A side conversation in the same session, such as a title request, does not
// reset the main conversation.
func TestInterleavedBranches(t *testing.T) {
	r := newRecorder(t, newTracker())
	main, _ := r.record("s", conversation(3))
	side := llm.Call{Input: []llm.Message{msg("system", "Write a title."), msg("user", "q0 a0")}}
	r.record("s", side)
	_, d := r.record("s", conversation(4))
	if d.BaseSpanID != main || len(d.Input) != 2 {
		t.Fatalf("main conversation after a side query: base %s, %d recorded; want %s, 2", d.BaseSpanID, len(d.Input), main)
	}
}

// Calls of one session may finish in any order, concurrently. Each span
// still rebuilds to its full input, so no message is lost.
func TestConcurrentCalls(t *testing.T) {
	tr := newTracker()
	var mu sync.Mutex
	spans := map[string]Delta{}
	calls := map[string]llm.Call{}
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			c := conversation(1 + i%16)
			d, commit := tr.Diff("s", c)
			id := fmt.Sprintf("span-%d", i)
			mu.Lock()
			spans[id], calls[id] = d, c
			mu.Unlock()
			commit(id)
		})
	}
	wg.Wait()
	for id, c := range calls {
		if got := rebuild(t, spans, id); !reflect.DeepEqual(got, c.Input) {
			t.Fatalf("%s rebuilds to %v, want %v", id, got, c.Input)
		}
	}
}
