package events

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAppendAssignsSequenceAndReplays(t *testing.T) {
	l, err := New("")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"a", "b", "c"} {
		l.Append(Event{Type: TypeLog, Line: line})
	}

	evs, closed, _ := l.Since(0)
	if closed || len(evs) != 3 {
		t.Fatalf("Since(0) = %d events, closed=%v", len(evs), closed)
	}
	for i, e := range evs {
		if e.Seq != int64(i+1) || e.TS.IsZero() {
			t.Fatalf("event %d has seq=%d ts=%v", i, e.Seq, e.TS)
		}
	}

	evs, _, _ = l.Since(2)
	if len(evs) != 1 || evs[0].Line != "c" {
		t.Fatalf("Since(2) = %+v", evs)
	}
	if evs, _, _ = l.Since(3); len(evs) != 0 {
		t.Fatalf("Since(3) = %+v, want none", evs)
	}
}

func TestFollowersAreWoken(t *testing.T) {
	l, _ := New("")
	_, _, changed := l.Since(0)

	go func() {
		time.Sleep(10 * time.Millisecond)
		l.Append(Event{Type: TypeLog, Line: "x"})
	}()
	select {
	case <-changed:
	case <-time.After(2 * time.Second):
		t.Fatal("follower not woken by Append")
	}

	_, _, changed = l.Since(1)
	l.Close()
	select {
	case <-changed:
	case <-time.After(2 * time.Second):
		t.Fatal("follower not woken by Close")
	}
	if _, closed, _ := l.Since(1); !closed {
		t.Fatal("log not closed")
	}
	l.Append(Event{Type: TypeLog, Line: "ignored"})
	if evs, _, _ := l.Since(0); len(evs) != 1 {
		t.Fatalf("append after close was recorded: %d events", len(evs))
	}
}

func TestPersistAndLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.ndjson")
	l, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	l.Append(Event{Type: TypeLog, Line: "hello"})
	l.Append(Event{Type: TypeResult, Status: StatusSucceeded})
	l.Close()

	loaded, err := Load(path, "builder restarted")
	if err != nil {
		t.Fatal(err)
	}
	evs, closed, _ := loaded.Since(0)
	if !closed || len(evs) != 2 {
		t.Fatalf("loaded %d events, closed=%v", len(evs), closed)
	}
	if r := loaded.Result(); r == nil || r.Status != StatusSucceeded {
		t.Fatalf("Result() = %+v", r)
	}
}

func TestLoadMarksUnfinishedBuildFailed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.ndjson")
	l, _ := New(path)
	l.Append(Event{Type: TypeLog, Line: "compiling"})
	l.Close() // simulates a crash before the result

	loaded, err := Load(path, "builder restarted")
	if err != nil {
		t.Fatal(err)
	}
	r := loaded.Result()
	if r == nil || r.Status != StatusFailed || r.Error != "builder restarted" || r.Seq != 2 {
		t.Fatalf("Result() = %+v", r)
	}

	// The failure is persisted, so loading again does not add another.
	b, _ := os.ReadFile(path)
	if n := strings.Count(string(b), "\n"); n != 2 {
		t.Fatalf("file has %d lines, want 2", n)
	}
	again, _ := Load(path, "builder restarted")
	if evs, _, _ := again.Since(0); len(evs) != 2 {
		t.Fatalf("second load has %d events", len(evs))
	}
}

func TestLoadSkipsCorruptLinesKeepingSeqs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.ndjson")
	content := `{"seq":1,"type":"log","ts":"2026-12-01T00:00:00Z","line":"a"}
{"seq":2,"type":"log","ts":"2026-1
{"seq":3,"type":"log","ts":"2026-12-01T00:00:01Z","line":"c"}
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := Load(path, "builder restarted")
	if err != nil {
		t.Fatal(err)
	}
	evs, _, _ := l.Since(1)
	if len(evs) != 2 || evs[0].Seq != 3 || evs[0].Line != "c" {
		t.Fatalf("Since(1) = %+v, want seq 3 then the result", evs)
	}
	if r := l.Result(); r == nil || r.Seq != 4 {
		t.Fatalf("Result() = %+v, want seq 4", r)
	}
	if evs, _, _ := l.Since(3); len(evs) != 1 || evs[0].Seq != 4 {
		t.Fatalf("Since(3) = %+v", evs)
	}
}
