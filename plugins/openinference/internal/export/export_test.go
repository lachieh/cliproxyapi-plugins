package export

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/capture"
	"github.com/lachieh/cliproxyapi-plugins/plugins/openinference/internal/config"
)

// A stalled collector must never block Enqueue: once the queue is full,
// exchanges are dropped and one warning is logged per 100 drops.
func TestEnqueueDropsWhenCollectorStalls(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer srv.Close()

	var mu sync.Mutex
	var warnings int
	log := func(level, _ string, _ map[string]any) {
		if level == "warn" {
			mu.Lock()
			warnings++
			mu.Unlock()
		}
	}
	cfg, err := config.Parse([]byte("endpoint: " + srv.URL + "\nqueue-size: 2\ntimeout-seconds: 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(cfg, log, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}

	x := capture.Exchange{SourceFormat: "openai", Request: []byte(`{"messages":[]}`), Response: []byte(`{}`), Outcome: "succeeded"}
	start := time.Now()
	for range 500 {
		p.Enqueue(x)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Enqueue blocked for %s", elapsed)
	}
	_, _, dropped := p.Stats()
	if dropped == 0 {
		t.Error("nothing dropped with a stalled collector")
	}
	mu.Lock()
	if want := int(dropped/100) + 1; warnings > want {
		t.Errorf("%d warnings for %d drops, want at most %d", warnings, dropped, want)
	}
	mu.Unlock()

	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p.Close(ctx)
	p.Enqueue(x) // after Close: ignored, must not panic
}

// Requests made with a key listed in skip-keys are not exported; other keys' are.
func TestSkipKeysAreNotExported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	cfg, err := config.Parse([]byte("endpoint: " + srv.URL + "\nkeys:\n  laptop: sk-laptop\n  memory: sk-memory\nskip-keys: [memory]\n"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(cfg, func(string, string, map[string]any) {}, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	x := capture.Exchange{SourceFormat: "openai", Request: []byte(`{"messages":[]}`), Response: []byte(`{}`), Outcome: "succeeded"}
	x.CallerScope = config.CallerScope("sk-memory")
	p.Enqueue(x)
	x.CallerScope = config.CallerScope("sk-laptop")
	p.Enqueue(x)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p.Close(ctx)
	if exported, failed, _ := p.Stats(); exported != 1 || failed != 0 {
		t.Errorf("exported %d, failed %d; want 1 exported (the laptop request), 0 failed", exported, failed)
	}
}
