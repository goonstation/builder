// Package manager tracks builds: it enforces one build per server and a
// global concurrency limit, runs builds in the background, persists their
// event logs, and prunes old builds.
package manager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"goonstation-builder/internal/build"
	"goonstation-builder/internal/events"
)

// Errors returned by Start.
var (
	ErrServerBusy = errors.New("a build is already running for this server")
	ErrExists     = errors.New("a build with this id already exists")
	ErrShutdown   = errors.New("builder is shutting down")
)

// Executor runs a build and returns its result event.
type Executor func(ctx context.Context, b *Build, em build.Emitter) events.Event

// Build is one tracked build.
type Build struct {
	ID        string
	ServerID  string
	Dir       string // holds events.ndjson and artifacts
	Log       *events.Log
	StartedAt time.Time
	// Spec is nil for builds loaded from disk after a restart.
	Spec *build.Spec

	cancel context.CancelFunc
	done   chan struct{}
}

// Running reports whether the build is still in progress.
func (b *Build) Running() bool {
	select {
	case <-b.done:
		return false
	default:
		return true
	}
}

// Done is closed when the build finishes.
func (b *Build) Done() <-chan struct{} { return b.done }

// Manager owns all builds.
type Manager struct {
	dataDir string
	keep    int
	exec    Executor
	logger  *slog.Logger

	mu       sync.Mutex
	builds   map[string]*Build
	running  map[string]*Build // by server id
	shutdown bool

	sem    chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New creates a manager rooted at dataDir.
func New(dataDir string, maxConcurrent, keep int, exec Executor, logger *slog.Logger) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		dataDir: dataDir,
		keep:    keep,
		exec:    exec,
		logger:  logger,
		builds:  map[string]*Build{},
		running: map[string]*Build{},
		sem:     make(chan struct{}, maxConcurrent),
		ctx:     ctx,
		cancel:  cancel,
	}
}

// ServerDir is the workspace for one game server.
func (m *Manager) ServerDir(serverID string) string {
	return filepath.Join(m.dataDir, "servers", serverID)
}

func (m *Manager) buildDir(serverID, id string) string {
	return filepath.Join(m.ServerDir(serverID), "builds", id)
}

// Load registers builds persisted by a previous run. Any build that never
// finished is marked failed so goonhub sees it end.
func (m *Manager) Load() error {
	matches, err := filepath.Glob(filepath.Join(m.dataDir, "servers", "*", "builds", "*", "events.ndjson"))
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, path := range matches {
		dir := filepath.Dir(path)
		id := filepath.Base(dir)
		serverID := filepath.Base(filepath.Dir(filepath.Dir(dir)))
		l, err := events.Load(path, "builder restarted")
		if err != nil {
			m.logger.Warn("skipping unreadable build log", "path", path, "err", err)
			continue
		}
		done := make(chan struct{})
		close(done)
		var started time.Time
		if evs, _, _ := l.Since(0); len(evs) > 0 {
			started = evs[0].TS
		}
		m.builds[id] = &Build{ID: id, ServerID: serverID, Dir: dir, Log: l, StartedAt: started, done: done}
	}
	return nil
}

// Start registers and launches a build for spec.
func (m *Manager) Start(spec *build.Spec) (*Build, error) {
	id := strconv.FormatInt(spec.BuildID, 10)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shutdown {
		return nil, ErrShutdown
	}
	if _, ok := m.running[spec.ServerID]; ok {
		return nil, ErrServerBusy
	}
	if _, ok := m.builds[id]; ok {
		return nil, ErrExists
	}

	dir := m.buildDir(spec.ServerID, id)
	if _, err := os.Stat(dir); err == nil {
		return nil, ErrExists
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create build dir: %w", err)
	}
	l, err := events.New(filepath.Join(dir, "events.ndjson"))
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(m.ctx)
	b := &Build{
		ID:        id,
		ServerID:  spec.ServerID,
		Dir:       dir,
		Log:       l,
		StartedAt: time.Now().UTC(),
		Spec:      spec,
		cancel:    cancel,
		done:      make(chan struct{}),
	}
	m.builds[id] = b
	m.running[spec.ServerID] = b

	m.wg.Add(1)
	go m.run(ctx, b)
	return b, nil
}

func (m *Manager) run(ctx context.Context, b *Build) {
	defer m.wg.Done()
	em := &emitter{log: b.Log}
	logger := m.logger.With("build", b.ID, "server", b.ServerID)
	logger.Info("build started", "mapSwitch", b.Spec.MapSwitch)

	result := m.acquireAndRun(ctx, b, em)
	if result.Status == events.StatusCancelled && m.ctx.Err() != nil {
		result.Status = events.StatusFailed
		result.Error = "builder shutting down"
	}

	// Secrets are not needed once the build has finished.
	b.Spec.Config.Secrets = ""
	b.Spec.BuildEnv = nil

	b.Log.Append(result)
	b.Log.Close()
	b.cancel()

	m.mu.Lock()
	delete(m.running, b.ServerID)
	m.mu.Unlock()

	logger.Info("build finished", "status", result.Status)
	// Prune before signalling done, so Done() observers see a settled state.
	m.prune(b.ServerID)
	close(b.done)
}

func (m *Manager) acquireAndRun(ctx context.Context, b *Build, em *emitter) (result events.Event) {
	select {
	case m.sem <- struct{}{}:
	default:
		em.Log("Waiting for a free build slot", "")
		select {
		case m.sem <- struct{}{}:
		case <-ctx.Done():
			return events.Event{Type: events.TypeResult, Status: events.StatusCancelled}
		}
	}
	defer func() { <-m.sem }()

	defer func() {
		if r := recover(); r != nil {
			m.logger.Error("build panicked", "build", b.ID, "panic", r)
			result = events.Event{Type: events.TypeResult, Status: events.StatusFailed, Error: fmt.Sprintf("internal error: %v", r)}
		}
	}()

	if ctx.Err() != nil {
		return events.Event{Type: events.TypeResult, Status: events.StatusCancelled}
	}
	result = m.exec(ctx, b, em)
	result.Type = events.TypeResult
	if result.Status == "" {
		result.Status = events.StatusFailed
	}
	return result
}

// Get returns a build by id.
func (m *Manager) Get(id string) (*Build, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.builds[id]
	return b, ok
}

// Cancel stops a running build. It reports whether the build was running.
func (m *Manager) Cancel(id string) (found, wasRunning bool) {
	m.mu.Lock()
	b, ok := m.builds[id]
	m.mu.Unlock()
	if !ok {
		return false, false
	}
	if !b.Running() {
		return true, false
	}
	b.cancel()
	return true, true
}

// Running returns the builds in progress.
func (m *Manager) Running() []*Build {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Build, 0, len(m.running))
	for _, b := range m.running {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ServerID < out[j].ServerID })
	return out
}

// IfAlone runs fn if b is the only build in progress (running or waiting for
// a slot), and reports whether it did. No other build can start while fn
// runs, so fn may act on shared state, such as the build user's processes,
// without disturbing another build.
func (m *Manager) IfAlone(b *Build, fn func()) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.running) != 1 || m.running[b.ServerID] != b {
		return false
	}
	fn()
	return true
}

// Drain rejects new builds and waits for all accepted builds, including queued
// ones. The caller can use Shutdown to cancel them if the deadline expires.
func (m *Manager) Drain(ctx context.Context) error {
	return m.stop(ctx, false)
}

// Shutdown cancels running builds and waits for them to record a result.
func (m *Manager) Shutdown(ctx context.Context) error {
	return m.stop(ctx, true)
}

func (m *Manager) stop(ctx context.Context, force bool) error {
	m.mu.Lock()
	m.shutdown = true
	m.mu.Unlock()
	if force {
		m.cancel()
	}

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// prune deletes all but the newest keep finished builds of a server.
func (m *Manager) prune(serverID string) {
	m.mu.Lock()
	var finished []*Build
	for _, b := range m.builds {
		if b.ServerID == serverID && m.running[serverID] != b {
			finished = append(finished, b)
		}
	}
	sort.Slice(finished, func(i, j int) bool { return idNum(finished[i].ID) > idNum(finished[j].ID) })
	var remove []*Build
	if len(finished) > m.keep {
		remove = finished[m.keep:]
		for _, b := range remove {
			delete(m.builds, b.ID)
		}
	}
	m.mu.Unlock()

	for _, b := range remove {
		if err := os.RemoveAll(b.Dir); err != nil {
			m.logger.Warn("failed to prune build", "build", b.ID, "err", err)
		}
	}
}

func idNum(id string) int64 {
	n, _ := strconv.ParseInt(id, 10, 64)
	return n
}

// emitter adapts the pipeline's Emitter interface to an event log.
type emitter struct {
	log *events.Log
}

func (e *emitter) Log(line, group string) {
	e.log.Append(events.Event{Type: events.TypeLog, Stream: "out", Group: group, Line: line})
}

func (e *emitter) Output(stream, line string) {
	e.log.Append(events.Event{Type: events.TypeLog, Stream: stream, Line: line})
}

func (e *emitter) Commit(hash string) {
	e.log.Append(events.Event{Type: events.TypeCommit, Commit: hash})
}

func (e *emitter) TestMerge(prID int, commit string, merged bool, conflicts string) {
	m := merged
	e.log.Append(events.Event{Type: events.TypeTestMerge, PRID: prID, Commit: commit, Merged: &m, Conflicts: conflicts})
}
