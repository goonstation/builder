// Package events implements the per-build event log that goonhub streams.
//
// Every event gets a monotonically increasing sequence number. The log is
// held in memory (for live followers and replay) and appended to an NDJSON
// file so finished builds can be replayed after a builder restart.
package events

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"sync"
	"time"
)

// Event types.
const (
	TypeLog       = "log"
	TypeCommit    = "commit"
	TypeTestMerge = "testmerge"
	TypeHeartbeat = "heartbeat"
	TypeResult    = "result"
)

// Result statuses.
const (
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
	StatusCancelled = "cancelled"
)

// Artifact describes a downloadable build output.
type Artifact struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Event is a single line of the event stream. Fields that do not apply to an
// event's type are omitted from its JSON.
type Event struct {
	Seq  int64     `json:"seq,omitempty"`
	Type string    `json:"type"`
	TS   time.Time `json:"ts"`

	// log
	Stream string `json:"stream,omitempty"`
	Group  string `json:"group,omitempty"`
	Line   string `json:"line,omitempty"`

	// commit / testmerge
	Commit string `json:"commit,omitempty"`

	// testmerge
	PRID      int    `json:"prId,omitempty"`
	Merged    *bool  `json:"merged,omitempty"`
	Conflicts string `json:"conflicts,omitempty"`

	// result
	Status       string     `json:"status,omitempty"`
	Error        string     `json:"error,omitempty"`
	BranchCommit string     `json:"branchCommit,omitempty"`
	Author       string     `json:"author,omitempty"`
	Message      string     `json:"message,omitempty"`
	Artifacts    []Artifact `json:"artifacts,omitempty"`
}

// Log is an append-only, replayable, followable event log for one build.
type Log struct {
	mu      sync.Mutex
	events  []Event
	closed  bool
	changed chan struct{}
	file    *os.File
	now     func() time.Time
}

// New creates an empty log that also appends to path (if path is not empty).
func New(path string) (*Log, error) {
	l := &Log{changed: make(chan struct{}), now: time.Now}
	if path != "" {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open event log: %w", err)
		}
		l.file = f
	}
	return l, nil
}

// Load reads a persisted event log. If it has no result event, a failed
// result with reason is appended (and persisted), so followers always see the
// build end. The returned log is closed.
func Load(path, reason string) (*Log, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	l := &Log{changed: make(chan struct{}), now: time.Now}
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			// Lines that don't parse (a write cut short by a crash) and any
			// that break the sequence are dropped; seq numbers already
			// handed to followers are kept as they are.
			var e Event
			if jerr := json.Unmarshal(line, &e); jerr == nil && e.Seq > l.lastSeq() {
				l.events = append(l.events, e)
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}

	if last := l.lastResult(); last == nil {
		af, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, err
		}
		l.file = af
		l.Append(Event{Type: TypeResult, Status: StatusFailed, Error: reason})
	}
	l.Close()
	return l, nil
}

// lastSeq is the sequence number of the newest event, or 0.
func (l *Log) lastSeq() int64 {
	if len(l.events) == 0 {
		return 0
	}
	return l.events[len(l.events)-1].Seq
}

func (l *Log) lastResult() *Event {
	for i := len(l.events) - 1; i >= 0; i-- {
		if l.events[i].Type == TypeResult {
			return &l.events[i]
		}
	}
	return nil
}

// Append adds an event, assigning its sequence number and timestamp.
// Appending to a closed log is a no-op.
func (l *Log) Append(e Event) Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return e
	}
	e.Seq = l.lastSeq() + 1
	if e.TS.IsZero() {
		e.TS = l.now().UTC()
	}
	l.events = append(l.events, e)
	if l.file != nil {
		if b, err := json.Marshal(e); err == nil {
			_, _ = l.file.Write(append(b, '\n'))
		}
	}
	close(l.changed)
	l.changed = make(chan struct{})
	return e
}

// Close marks the log finished, waking all followers.
func (l *Log) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	l.closed = true
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
	close(l.changed)
}

// Since returns events with seq > after, whether the log is closed, and a
// channel that is closed when more events arrive (or the log closes).
func (l *Log) Since(after int64) (evs []Event, closed bool, changed <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// Sequence numbers increase but may have gaps (see Load).
	i := sort.Search(len(l.events), func(i int) bool { return l.events[i].Seq > after })
	if i < len(l.events) {
		evs = append([]Event(nil), l.events[i:]...)
	}
	return evs, l.closed, l.changed
}

// Result returns the final result event, if the build has one.
func (l *Log) Result() *Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r := l.lastResult(); r != nil {
		c := *r
		return &c
	}
	return nil
}
